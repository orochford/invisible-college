package webtools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"dixie/internal/agent"
)

// The workspace tools outside the library: write_file, run_shell, system_info, run_python (tools.py). Paths are
// confined to the workspace and secrets files refused exactly as Python does (agent.ResolveInWorkspace); the
// approval flags are the catalog's (write_file, run_shell and run_python ask).

func init() {
	add("write_file", writeFile)
	add("run_shell", runShell)
	add("system_info", systemInfo)
	add("run_python", runPython, func(env *agent.NativeEnv) bool { return pythonExe(env) != "" })
}

func workspace(env *agent.NativeEnv) string {
	if env.Workspace != "" {
		return env.Workspace
	}
	return agent.DefaultWorkspace()
}

func writeFile(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	ws := workspace(env)
	p, err := agent.ResolveInWorkspace(ws, a.Str("path", ""))
	if err != nil {
		return "", err
	}
	content := a.Str("content", "")
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(content), 0o666); err != nil {
		return "", err
	}
	root, _ := agent.ResolveInWorkspace(ws, ".")
	rel, err := filepath.Rel(root, p)
	if err != nil {
		rel = p
	}
	return fmt.Sprintf("Wrote %d chars to %s.", utf8.RuneCountInString(content), filepath.ToSlash(rel)), nil
}

// shellCommand is asyncio.create_subprocess_shell's shell: /bin/sh -c, or cmd.exe /c on Windows.
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, os.Getenv("ComSpec"), "/c", command)
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}

// runMerged runs cmd with stdout and stderr together; timedOut when the timeout killed it. The exit code is
// Python's returncode (minus the signal number when killed by one).
func runMerged(cmd *exec.Cmd, timeout time.Duration) (code int, out []byte, timedOut bool, err error) {
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return 0, nil, false, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(timeout):
		cmd.Process.Kill()
		<-done
		return 0, buf.Bytes(), true, nil
	}
	if cmd.ProcessState == nil {
		return 0, buf.Bytes(), false, err
	}
	code = cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && runtime.GOOS != "windows" && ws.Signaled() {
		code = -int(ws.Signal())
	}
	return code, buf.Bytes(), false, nil
}

func clamp(n, lo, hi int) int { return max(lo, min(n, hi)) }

func runShell(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	t, err := intArg(a, "timeout", 60)
	if err != nil {
		return "", err
	}
	t = clamp(t, 1, 300)
	cmd := shellCommand(context.WithoutCancel(ctx), a.Str("command", ""))
	cmd.Dir = workspace(env)
	code, out, timedOut, err := runMerged(cmd, time.Duration(t)*time.Second)
	if err != nil {
		return "", err
	}
	if timedOut {
		return "", agent.Errorf("command timed out after %ds", t)
	}
	return truncate(fmt.Sprintf("exit code %d\n\n%s", code, PyDecodeUTF8(out))), nil
}

// sysinfoSections is SYSINFO_COMMANDS, in order.
var sysinfoSections = []struct {
	name string
	cmds []string
}{
	{"overview", []string{"hostname", "uname -srm", "uptime", "cat /etc/os-release | head -2"}},
	{"disk", []string{"df -h -x tmpfs -x devtmpfs -x squashfs -x overlay"}},
	{"memory", []string{"free -h"}},
	{"processes", []string{"ps -eo pid,user,%cpu,%mem,etime,comm --sort=-%mem | head -12"}},
	{"services", []string{"systemctl --failed --no-legend --no-pager || true",
		"systemctl list-units --type=service --state=running --no-legend --no-pager | head -25"}},
	{"network", []string{"ip -brief addr", "ss -ltnH | awk '{print $4}' | sort -u | head -30"}},
	{"docker", []string{"docker ps --format '{{.Names}}  {{.Image}}  {{.Status}}'"}},
	{"logs", []string{"journalctl -p err -n 20 --no-pager 2>/dev/null || echo 'journal not readable'"}},
}

func systemInfo(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	section := a.Str("section", "overview")
	var names []string
	if section == "all" {
		for _, s := range sysinfoSections {
			names = append(names, s.name)
		}
	} else {
		names = []string{section}
	}
	var out []string
	for _, sec := range names {
		var cmds []string
		found := false
		for _, s := range sysinfoSections {
			if s.name == sec {
				cmds, found = s.cmds, true
			}
		}
		if !found {
			return "", agent.Errorf("unknown section '%s'", sec)
		}
		out = append(out, "## "+sec)
		for _, c := range cmds {
			_, data, timedOut, err := runMerged(shellCommand(context.WithoutCancel(ctx), c), 15*time.Second)
			if err != nil {
				return "", err
			}
			text := PyDecodeUTF8(data)
			if timedOut {
				text = "(timed out)"
			}
			out = append(out, "$ "+c+"\n"+strings.TrimRight(text, " \t\n\r\v\f"))
		}
	}
	return truncate(strings.Join(out, "\n")), nil
}

// pythonExe is the interpreter run_python uses: DIXIE_PYTHON, the checkout's .venv (the worker's own Python,
// sys.executable, with pandas and numpy), or python3 / python on PATH. "" = none: the tool is left out.
func pythonExe(env *agent.NativeEnv) string {
	if p := os.Getenv("DIXIE_PYTHON"); p != "" {
		return p
	}
	if env.Repo != "" {
		for _, rel := range []string{".venv/bin/python", ".venv/Scripts/python.exe"} {
			if p := filepath.Join(env.Repo, rel); fileExists(p) {
				return p
			}
		}
	}
	for _, n := range []string{"python3", "python"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func runPython(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	t, err := intArg(a, "timeout", 120)
	if err != nil {
		return "", err
	}
	t = clamp(t, 1, 600)
	py := pythonExe(env)
	if py == "" {
		return "", agent.Errorf("no Python interpreter: install Python 3 or set DIXIE_PYTHON")
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), py, "-c", a.Str("code", ""))
	cmd.Dir = workspace(env)
	code, out, timedOut, err := runMerged(cmd, time.Duration(t)*time.Second)
	if err != nil {
		return "", err
	}
	if timedOut {
		return "", agent.Errorf("script timed out after %ds", t)
	}
	return truncate(fmt.Sprintf("exit code %d\n\n%s", code, PyDecodeUTF8(out))), nil
}

// PyDecodeUTF8 is bytes.decode('utf-8', errors='replace'): each maximal invalid subpart becomes one U+FFFD.
func PyDecodeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || n > 1 {
			sb.WriteRune(r)
			i += n
			continue
		}
		sb.WriteRune(utf8.RuneError)
		i += maximalSubpart(b[i:])
	}
	return sb.String()
}

// maximalSubpart is how many bytes of an invalid sequence Python replaces at once (Unicode table 3-7).
func maximalSubpart(b []byte) int {
	c := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		need = 2
	case c == 0xED:
		need, hi = 2, 0x9F
	case c == 0xF0:
		need, lo = 3, 0x90
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	case c == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	n := 1
	for k := 0; k < need && n < len(b); k++ {
		x := b[n]
		if k == 0 {
			if x < lo || x > hi {
				break
			}
		} else if x < 0x80 || x > 0xBF {
			break
		}
		n++
	}
	return n
}

var _ = errors.New
