package localmodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"dixie/internal/httperr"
	"dixie/internal/paths"
)

// Server is one llama-server process for one model, started on first use and stopped after Idle without
// requests. Several Dixie processes on one machine (the server, `dixie job ...`) share it: the one that starts
// it holds a lock file in RunDir and writes the port and pids beside it; the others find it there and use it,
// and take over (or restart it) when its owner has gone. A crashed server is restarted on the next request.
type Server struct {
	Model   *Model
	Binary  string        // llama-server ("" = Binary())
	Threads int           // -t (0 = Threads())
	Idle    time.Duration // stop after this long unused (0 = IdleTimeout())
	HTTP    *http.Client

	mu      sync.Mutex
	base    string    // http://127.0.0.1:PORT of the running server ("" = none known)
	cmd     *exec.Cmd // our child, when we own it
	exited  chan struct{}
	adopted int       // pid of a server we took over from an owner that has gone (we stop it when idle)
	owned   bool      // we hold the lock file
	used    time.Time // last request (ours), or last time the server's counters moved (others')
	tokens  float64   // the server's prompt-token counter at the last idle check
	crashes []time.Time
	stderr  *tailBuffer
	reaper  bool
}

// state is the file beside the lock: where the server listens and who runs it.
type state struct {
	Port      int    `json:"port"`
	ServerPID int    `json:"server_pid"`
	OwnerPID  int    `json:"owner_pid"`
	Model     string `json:"model"` // the GGUF path it serves
}

// RunDir holds the lock and state files: $DIXIE_RUN_DIR, else ~/.cache/dixie/run.
func RunDir() string {
	if d := os.Getenv("DIXIE_RUN_DIR"); d != "" {
		return d
	}
	return paths.CacheSub("run")
}

// IdleTimeout is $DIXIE_MODEL_IDLE seconds (as the worker's), else 10 minutes.
func IdleTimeout() time.Duration {
	if n, err := strconv.Atoi(os.Getenv("DIXIE_MODEL_IDLE")); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 10 * time.Minute
}

// Threads is $DIXIE_LOCAL_THREADS, else half the CPUs (at least 1, at most 8): the models answer searches
// while imports and the database share the machine.
func Threads() int {
	if n, err := strconv.Atoi(os.Getenv("DIXIE_LOCAL_THREADS")); err == nil && n > 0 {
		return n
	}
	return min(8, max(1, numCPU()/2))
}

const (
	startTimeout = 3 * time.Minute // loading 1.2 GB from a cold disk
	crashWindow  = 2 * time.Minute
	maxCrashes   = 3
)

func (s *Server) key() string {
	return strings.TrimSuffix(filepath.Base(s.Model.File), filepath.Ext(s.Model.File))
}

func (s *Server) lockPath() string  { return filepath.Join(RunDir(), s.key()+".lock") }
func (s *Server) statePath() string { return filepath.Join(RunDir(), s.key()+".json") }

func (s *Server) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func (s *Server) idle() time.Duration {
	if s.Idle > 0 {
		return s.Idle
	}
	return IdleTimeout()
}

// URL returns the base URL of a healthy server for this model, starting one if needed.
func (s *Server) URL(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used = time.Now()
	if s.base != "" {
		switch {
		case s.owned && s.cmd != nil:
			if s.running() {
				return s.base, nil
			}
		case s.owned: // adopted
			if pidAlive(s.adopted) && s.healthy(ctx, s.base) {
				return s.base, nil
			}
			s.dropLock()
		default: // another process's: still there, and its owner too (else take it over below)
			if st, ok := s.readState(); ok && "http://127.0.0.1:"+strconv.Itoa(st.Port) == s.base &&
				pidAlive(st.OwnerPID) && s.healthy(ctx, s.base) {
				return s.base, nil
			}
		}
	}
	s.base, s.adopted = "", 0
	deadline := time.Now().Add(startTimeout)
	for {
		if st, ok := s.readState(); ok && st.Model == s.Model.Path() {
			url := "http://127.0.0.1:" + strconv.Itoa(st.Port)
			if pidAlive(st.ServerPID) && s.healthy(ctx, url) {
				if !pidAlive(st.OwnerPID) {
					// its owner has gone (killed without stopping it): take it over, so it is still stopped when idle
					if s.takeLock(st.OwnerPID) {
						s.owned, s.adopted = true, st.ServerPID
						st.OwnerPID = os.Getpid()
						s.writeState(st)
					}
				}
				s.base = url
				s.startReaper()
				return url, nil
			}
		}
		if s.takeLock(0) {
			url, err := s.start(ctx)
			if err != nil {
				s.dropLock()
				return "", err
			}
			s.base = url
			s.startReaper()
			return url, nil
		}
		// another process holds the lock: it is starting the server; wait for its state file
		if time.Now().After(deadline) {
			return "", fmt.Errorf("llama-server for %s: another process holds %s and its server never became ready",
				s.Model.Name, s.lockPath())
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Failed tells the server that a request to url failed at the transport level: if the process is gone, the
// next URL starts a new one.
func (s *Server) Failed(url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base == url && !s.healthy(context.Background(), url) {
		s.base = ""
	}
}

// takeLock creates the lock file with our pid. A lock left by a process that no longer runs (or by staleOwner,
// an owner known to be gone) is removed first.
func (s *Server) takeLock(staleOwner int) bool {
	if s.owned {
		return true
	}
	if err := os.MkdirAll(RunDir(), 0o755); err != nil {
		return false
	}
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			s.owned = true
			return true
		}
		b, rerr := os.ReadFile(s.lockPath())
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if rerr == nil && pid > 0 && pid != staleOwner && pidAlive(pid) {
			return false
		}
		if rerr == nil && pid == 0 {
			// being written right now, or a torn file: stale only if it is old
			if st, err := os.Stat(s.lockPath()); err == nil && time.Since(st.ModTime()) < 10*time.Second {
				return false
			}
		}
		os.Remove(s.lockPath())
	}
	return false
}

func (s *Server) dropLock() {
	if s.owned {
		os.Remove(s.statePath())
		os.Remove(s.lockPath())
		s.owned = false
	}
}

func (s *Server) readState() (state, bool) {
	var st state
	b, err := os.ReadFile(s.statePath())
	if err != nil || json.Unmarshal(b, &st) != nil || st.Port == 0 {
		return st, false
	}
	return st, true
}

func (s *Server) writeState(st state) {
	b, _ := json.Marshal(st)
	tmp := s.statePath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, s.statePath())
	}
}

// Args is the llama-server command line for port.
func (s *Server) Args(port int) []string {
	m := s.Model
	threads := s.Threads
	if threads <= 0 {
		threads = Threads()
	}
	if m.Kind == "chat" { // OpenAI-compatible chat with the model's own template (tool calls where it has them)
		args := []string{"-m", m.Path(), "--host", "127.0.0.1", "--port", strconv.Itoa(port),
			"-t", strconv.Itoa(threads), "-tb", strconv.Itoa(threads), "-c", strconv.Itoa(max(m.Ctx, 2048)), "-np", "1",
			"--jinja", "--alias", m.Name, "--no-webui", "--metrics"}
		if m.NGL != "" {
			args = append(args, "-ngl", m.NGL)
		}
		return append(args, m.Args...)
	}
	args := []string{"-m", m.Path(), "--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"-t", strconv.Itoa(threads), "-tb", strconv.Itoa(threads),
		"-c", strconv.Itoa(m.Ctx), "-b", strconv.Itoa(m.Ctx), "-ub", strconv.Itoa(m.Ctx), "-np", "1",
		"--no-webui", "--metrics"}
	if m.NGL != "" {
		args = append(args, "-ngl", m.NGL)
	}
	if m.Kind == "rerank" {
		args = append(args, "--reranking")
	} else {
		args = append(args, "--embedding")
	}
	return append(args, m.Args...)
}

func (s *Server) start(ctx context.Context) (string, error) {
	bin := s.Binary
	if bin == "" {
		bin = Binary()
	}
	if _, err := exec.LookPath(bin); err != nil {
		return "", fmt.Errorf("local models need llama-server (%s not found): run scripts/build_llama.sh, set "+
			"DIXIE_LLAMA_SERVER, or DIXIE_MODELS_BACKEND=worker to use the Python worker", bin)
	}
	if _, err := os.Stat(s.Model.Path()); err != nil {
		return "", fmt.Errorf("local model %s is missing (%s): run scripts/build_llama.sh (MODELS_ONLY=1) or "+
			"`dixie models fetch`, or set DIXIE_MODELS_BACKEND=worker", s.Model.Name, s.Model.Path())
	}
	if err := s.checkCrashes(); err != nil {
		return "", err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ { // a port taken between our probe and llama-server's bind
		port, err := freePort()
		if err != nil {
			return "", err
		}
		cmd := exec.Command(bin, s.Args(port)...)
		s.stderr = &tailBuffer{max: 4000}
		cmd.Stdout, cmd.Stderr = s.stderr, s.stderr
		setChildAttrs(cmd)
		if err := cmd.Start(); err != nil {
			return "", fmt.Errorf("llama-server: %w", err)
		}
		exited := make(chan struct{})
		go func() { cmd.Wait(); close(exited) }()
		url := "http://127.0.0.1:" + strconv.Itoa(port)
		if err := s.waitReady(ctx, url, exited); err != nil {
			cmd.Process.Kill()
			<-exited
			lastErr = err
			if ctx.Err() != nil {
				return "", err
			}
			continue
		}
		s.cmd, s.exited, s.adopted = cmd, exited, 0
		s.writeState(state{Port: port, ServerPID: cmd.Process.Pid, OwnerPID: os.Getpid(), Model: s.Model.Path()})
		go s.watch(cmd, exited)
		log.Printf("localmodels: llama-server for %s on %s (pid %d)", s.Model.Name, url, cmd.Process.Pid)
		return url, nil
	}
	return "", lastErr
}

// watch notes a child that exits without being stopped: a crash, counted so a model that cannot run is not
// restarted forever.
func (s *Server) watch(cmd *exec.Cmd, exited chan struct{}) {
	<-exited
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != cmd {
		return // stopped on purpose
	}
	log.Printf("localmodels: llama-server for %s exited (%v): %s", s.Model.Name, cmd.ProcessState, s.stderr.tail(400))
	s.crashes = append(s.crashes, time.Now())
	s.cmd, s.base = nil, ""
	s.dropLock()
}

func (s *Server) checkCrashes() error {
	var recent []time.Time
	for _, t := range s.crashes {
		if time.Since(t) < crashWindow {
			recent = append(recent, t)
		}
	}
	s.crashes = recent
	if len(recent) >= maxCrashes {
		return fmt.Errorf("llama-server for %s crashed %d times in %v; last output: %s", s.Model.Name, len(recent),
			crashWindow, s.stderr.tail(400))
	}
	return nil
}

func (s *Server) running() bool {
	if s.exited == nil {
		return false
	}
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

func (s *Server) waitReady(ctx context.Context, url string, exited chan struct{}) error {
	deadline := time.Now().Add(startTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return fmt.Errorf("llama-server for %s exited while starting: %s", s.Model.Name, s.stderr.tail(600))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if s.healthy(ctx, url) {
			return nil
		}
	}
	return fmt.Errorf("llama-server for %s not ready after %v: %s", s.Model.Name, startTimeout, s.stderr.tail(600))
}

// healthy is GET /health answering 200 (503 while the model loads).
func (s *Server) healthy(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url+"/health", nil)
	resp, err := s.client().Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode == 200
}

// startReaper runs the idle check once per server while we own it.
func (s *Server) startReaper() {
	if s.reaper || !s.owned {
		return
	}
	s.reaper = true
	go func() {
		every := min(30*time.Second, max(time.Second, s.idle()/4))
		for {
			time.Sleep(every)
			s.mu.Lock()
			if !s.owned || s.base == "" {
				s.reaper = false
				s.mu.Unlock()
				return
			}
			// requests from other processes move the server's token counter
			if n, ok := s.promptTokens(s.base); ok && n != s.tokens {
				s.tokens, s.used = n, time.Now()
			}
			if time.Since(s.used) >= s.idle() {
				log.Printf("localmodels: stopping idle llama-server for %s", s.Model.Name)
				s.stopLocked()
				s.reaper = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
		}
	}()
}

func (s *Server) promptTokens(url string) (float64, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url+"/metrics", nil)
	resp, err := s.client().Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "llamacpp:prompt_tokens_total ") {
			n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "llamacpp:prompt_tokens_total ")), 64)
			return n, err == nil
		}
	}
	return 0, false
}

// Stop stops the server if this process runs it (the others keep theirs).
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked()
}

func (s *Server) stopLocked() {
	if !s.owned {
		s.base = ""
		return
	}
	if cmd := s.cmd; cmd != nil {
		s.cmd = nil
		terminate(cmd.Process)
		select {
		case <-s.exited:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-s.exited
		}
	} else if s.adopted > 0 {
		if p, err := os.FindProcess(s.adopted); err == nil {
			p.Kill()
		}
		s.adopted = 0
	}
	s.base = ""
	s.dropLock()
}

// post sends JSON to the model's server, starting it if needed; a request that fails because the process went
// away is retried once on a new one.
func (s *Server) post(ctx context.Context, path string, payload, out any, timeout time.Duration) error {
	raw, _ := json.Marshal(payload)
	for attempt := 0; ; attempt++ {
		url, err := s.URL(ctx)
		if err != nil {
			return err
		}
		status, body, err := s.do(ctx, url+path, raw, timeout)
		if err != nil {
			s.Failed(url)
			if attempt == 0 && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			return fmt.Errorf("llama-server %s%s: %w", s.Model.Name, path, err)
		}
		if status != 200 {
			return fmt.Errorf("llama-server %s%s failed (%d): %s", s.Model.Name, path, status, httperr.Reason(status, body))
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("llama-server %s%s: bad JSON: %w", s.Model.Name, path, err)
		}
		s.mu.Lock()
		s.used = time.Now()
		s.mu.Unlock()
		return nil
	}
}

func (s *Server) do(ctx context.Context, url string, raw []byte, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// tailBuffer keeps the last max bytes written (llama-server's output, for error messages).
type tailBuffer struct {
	mu  sync.Mutex
	b   []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) tail(n int) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.b
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return strings.TrimSpace(string(b))
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
