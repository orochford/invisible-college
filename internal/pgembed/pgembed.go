// Package pgembed runs the Postgres 16 (+ pgvector) that the packaged app bundles: initdb on first run, a
// server bound to 127.0.0.1 on a free port, and a clean stop on exit.
//
// The binaries are pgsql/{bin,lib,share} beside the executable (Windows), in the macOS bundle's
// Contents/Resources, or wherever $DIXIE_PG_BIN points (its bin folder). The cluster lives in paths.PGData(),
// its log in paths.Logs()/postgres.log, and the superuser's password (random, scram-sha-256) and preferred port
// in paths.Config()/postgres.json (mode 600). Nothing listens on another interface and no Unix socket is made.
//
// pg_ctl starts and stops the server on every platform: on Windows it drops administrator rights (postgres.exe
// refuses to run elevated) and stops the server through its signal emulation. A server another Dixie process
// started (the tray's serve, then `dixie job` in a terminal) is found through postmaster.pid and shared: only the
// process that started it stops it.
package pgembed

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
)

const User = "dixie"

// BinDir is the bundled Postgres's bin folder, or "" when there is none.
func BinDir() string {
	var cands []string
	if d := os.Getenv("DIXIE_PG_BIN"); d != "" {
		cands = append(cands, d)
	}
	for _, base := range []string{paths.ExeDir(), paths.Resources(), paths.Data()} {
		if base != "" {
			cands = append(cands, filepath.Join(base, "pgsql", "bin"))
		}
	}
	for _, d := range cands {
		if st, err := os.Stat(filepath.Join(d, paths.Exe("pg_ctl"))); err == nil && !st.IsDir() {
			return d
		}
	}
	return ""
}

// Wanted reports whether this process should use the bundled server: DIXIE_DB=embedded, or (DIXIE_DB unset or
// "auto") the app layout with bundled binaries and no DATABASE_URL of the user's own.
func Wanted() bool {
	switch strings.ToLower(os.Getenv("DIXIE_DB")) {
	case "embedded":
		return true
	case "external":
		return false
	}
	return paths.AppLayout() && os.Getenv("DATABASE_URL") == "" && BinDir() != ""
}

type state struct {
	Password string `json:"password"`
	Port     int    `json:"port"`
}

func stateFile() string { return filepath.Join(paths.Config(), "postgres.json") }

func loadState() (state, error) {
	var s state
	b, err := os.ReadFile(stateFile())
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func saveState(s state) error {
	if _, err := paths.Ensure(paths.Config()); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := stateFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, stateFile())
}

// Server is a running bundled Postgres.
type Server struct {
	Bin, Data string
	Port      int
	password  string
	owned     bool // this process started it, so Stop stops it
	Log       func(string)
}

// DSN connects to database db ("" = dixie) as the superuser.
func (s *Server) DSN(db string) string {
	if db == "" {
		db = "dixie"
	}
	u := url.URL{Scheme: "postgresql", User: url.UserPassword(User, s.password),
		Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port)), Path: "/" + db}
	return u.String()
}

// Owned reports whether this process started the server.
func (s *Server) Owned() bool { return s.owned }

func (s *Server) logf(f string, a ...any) {
	if s.Log != nil {
		s.Log(fmt.Sprintf(f, a...))
	}
}

func (s *Server) tool(name string) string { return filepath.Join(s.Bin, paths.Exe(name)) }

// Start initialises the cluster when it has none, then attaches to the running server or starts one, and makes
// sure the "dixie" database exists.
func Start(ctx context.Context, logf func(string)) (*Server, error) {
	bin := BinDir()
	if bin == "" {
		return nil, errors.New("the bundled Postgres was not found (pgsql/bin beside the app, or DIXIE_PG_BIN)")
	}
	s := &Server{Bin: bin, Data: paths.PGData(), Log: logf}
	st, err := loadState()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", stateFile(), err)
	}
	if _, err := os.Stat(filepath.Join(s.Data, "PG_VERSION")); err != nil {
		if st.Password == "" {
			st.Password = randomHex(24)
			if err := saveState(st); err != nil {
				return nil, err
			}
		}
		if err := s.initdb(ctx, st.Password); err != nil {
			return nil, err
		}
	} else if st.Password == "" {
		return nil, fmt.Errorf("%s has a cluster but %s has no password: restore the file, or move the folder away to start afresh", s.Data, stateFile())
	}
	s.password = st.Password
	if port, ok := s.runningPort(ctx); ok {
		s.Port = port
		s.logf("postgres: using the running server on 127.0.0.1:%d", port)
	} else {
		port := st.Port
		if port == 0 || !portFree(port) {
			if port, err = freePort(); err != nil {
				return nil, err
			}
		}
		if err := s.start(ctx, port); err != nil {
			// another process may have started it meanwhile
			if p, ok := s.runningPort(ctx); ok {
				s.Port = p
			} else {
				return nil, err
			}
		} else {
			s.Port, s.owned = port, true
		}
		if st.Port != s.Port {
			st.Port = s.Port
			saveState(st)
		}
	}
	if err := s.ensureDB(ctx, "dixie"); err != nil {
		s.Stop()
		return nil, err
	}
	return s, nil
}

func (s *Server) initdb(ctx context.Context, password string) error {
	if _, err := paths.Ensure(filepath.Dir(s.Data)); err != nil {
		return err
	}
	// initdb wants an empty or missing folder
	if ents, err := os.ReadDir(s.Data); err == nil && len(ents) > 0 {
		return fmt.Errorf("%s is not empty but holds no Postgres cluster (no PG_VERSION): move it away", s.Data)
	}
	pw, err := os.CreateTemp(paths.Config(), "pw-*")
	if err != nil {
		return err
	}
	defer os.Remove(pw.Name())
	pw.WriteString(password + "\n")
	pw.Close()
	s.logf("postgres: creating the database cluster in %s (first run)", s.Data)
	cmd := exec.CommandContext(ctx, s.tool("initdb"), "-D", s.Data, "-U", User, "-A", "scram-sha-256",
		"--pwfile="+pw.Name(), "-E", "UTF8", "--no-locale", "--no-instructions")
	out, err := cmd.CombinedOutput()
	if err != nil {
		os.RemoveAll(s.Data) // a half-made cluster would block the next try
		return fmt.Errorf("initdb: %w\n%s", err, tail(string(out), 2000))
	}
	// a desktop's settings: few connections, nothing listening beyond this machine
	conf := "\n# Invisible College\nlisten_addresses = '127.0.0.1'\nmax_connections = 60\n" +
		"shared_buffers = 128MB\nlog_destination = 'stderr'\nlogging_collector = off\n"
	if runtime.GOOS != "windows" {
		conf += "unix_socket_directories = ''\n"
	}
	f, err := os.OpenFile(filepath.Join(s.Data, "postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(conf)
	return err
}

func (s *Server) start(ctx context.Context, port int) error {
	if _, err := paths.Ensure(paths.Logs()); err != nil {
		return err
	}
	logFile := filepath.Join(paths.Logs(), "postgres.log")
	s.logf("postgres: starting on 127.0.0.1:%d (log %s)", port, logFile)
	cmd := exec.CommandContext(ctx, s.tool("pg_ctl"), "start", "-D", s.Data, "-l", logFile, "-w", "-t", "90",
		"-o", "-p "+strconv.Itoa(port))
	detach(cmd)
	// pg_ctl's own output goes to a file, not a pipe: the server it leaves running would otherwise hold the
	// pipe open (on Windows it inherits the handles) and the wait would never end
	ctlLog := filepath.Join(paths.Logs(), "pg_ctl.log")
	of, err := os.Create(ctlLog)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = of, of
	err = cmd.Run()
	of.Close()
	if err != nil {
		out, _ := os.ReadFile(ctlLog)
		lg, _ := os.ReadFile(logFile)
		return fmt.Errorf("pg_ctl start: %w\n%s\n%s", err, tail(string(out), 1000), tail(string(lg), 2000))
	}
	for i := 0; i < 60; i++ {
		if s.ping(ctx, port) == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("postgres started but does not answer on port %d", port)
}

// runningPort reads postmaster.pid (line 4 is the port) and checks the server answers with our password.
func (s *Server) runningPort(ctx context.Context) (int, bool) {
	f, err := os.Open(filepath.Join(s.Data, "postmaster.pid"))
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var lines []string
	for sc.Scan() && len(lines) < 4 {
		lines = append(lines, strings.TrimSpace(sc.Text()))
	}
	if len(lines) < 4 {
		return 0, false
	}
	port, err := strconv.Atoi(lines[3])
	if err != nil || port <= 0 {
		return 0, false
	}
	if s.ping(ctx, port) != nil {
		return 0, false
	}
	return port, true
}

func (s *Server) ping(ctx context.Context, port int) error {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	old := s.Port
	s.Port = port
	dsn := s.DSN("postgres")
	s.Port = old
	conn, err := pgx.Connect(c, dsn)
	if err != nil {
		return err
	}
	return conn.Close(c)
}

func (s *Server) ensureDB(ctx context.Context, name string) error {
	conn, err := pgx.Connect(ctx, s.DSN("postgres"))
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var ok bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=$1)", name).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
			return err
		}
	}
	return nil
}

// Stop stops the server if this process started it (fast shutdown: open sessions are ended, data is safe).
func (s *Server) Stop() error {
	if s == nil || !s.owned {
		return nil
	}
	s.owned = false
	s.logf("postgres: stopping")
	cmd := exec.Command(s.tool("pg_ctl"), "stop", "-D", s.Data, "-m", "fast", "-w", "-t", "60")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pg_ctl stop: %w: %s", err, tail(string(out), 500))
	}
	return nil
}

// StopAny stops the cluster's server whoever started it (the tray's Quit, the uninstaller).
func StopAny() error {
	bin := BinDir()
	if bin == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(paths.PGData(), "postmaster.pid")); err != nil {
		return nil
	}
	out, err := exec.Command(filepath.Join(bin, paths.Exe("pg_ctl")), "stop", "-D", paths.PGData(), "-m", "fast", "-w", "-t", "60").CombinedOutput()
	if err != nil {
		return fmt.Errorf("pg_ctl stop: %w: %s", err, tail(string(out), 500))
	}
	return nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func portFree(port int) bool {
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func tail(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}
