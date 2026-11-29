package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/paths"
	"dixie/internal/pgembed"
)

// Tools runs pg_dump and pg_restore: the bundled ones in the app, else DIXIE_PG_DUMP / DIXIE_PG_RESTORE, else the
// system's on PATH, else (DIXIE_PG_DOCKER=CONTAINER) the ones inside the Postgres container, through docker exec.
type Tools struct {
	Dump, Restore string
	Docker        string // container name: run the tools inside it
	DockerPort    int    // the server's port inside the container (default 5432)
}

// FindTools picks the tools as above.
func FindTools() (Tools, error) {
	if c := os.Getenv("DIXIE_PG_DOCKER"); c != "" {
		port, _ := strconv.Atoi(os.Getenv("DIXIE_PG_DOCKER_PORT"))
		return Tools{Dump: "pg_dump", Restore: "pg_restore", Docker: c, DockerPort: port}, nil
	}
	t := Tools{Dump: os.Getenv("DIXIE_PG_DUMP"), Restore: os.Getenv("DIXIE_PG_RESTORE")}
	look := func(name string) string {
		if d := pgembed.BinDir(); d != "" {
			p := d + string(os.PathSeparator) + paths.Exe(name)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		return ""
	}
	if t.Dump == "" {
		t.Dump = look("pg_dump")
	}
	if t.Restore == "" {
		t.Restore = look("pg_restore")
	}
	if t.Dump == "" || t.Restore == "" {
		return t, fmt.Errorf("no pg_dump/pg_restore: install the PostgreSQL client tools, or set DIXIE_PG_DOCKER to the Postgres container's name")
	}
	return t, nil
}

// conn is a DSN split into the libpq environment, so the password never shows in a process list.
type conn struct {
	host, port, user, password, db, sslmode string
}

func parseDSN(dsn string) (conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return conn{}, err
	}
	c := conn{host: cfg.Host, port: strconv.Itoa(int(cfg.Port)), user: cfg.User, password: cfg.Password, db: cfg.Database}
	if u, err := url.Parse(dsn); err == nil {
		c.sslmode = u.Query().Get("sslmode")
	}
	return c, nil
}

// command builds the tool's command for the database at dsn.
func (t Tools) command(ctx context.Context, tool string, dsn string, args ...string) (*exec.Cmd, error) {
	c, err := parseDSN(dsn)
	if err != nil {
		return nil, err
	}
	env := []string{"PGHOST=" + c.host, "PGPORT=" + c.port, "PGUSER=" + c.user, "PGPASSWORD=" + c.password, "PGDATABASE=" + c.db}
	if c.sslmode != "" {
		env = append(env, "PGSSLMODE="+c.sslmode)
	}
	var cmd *exec.Cmd
	if t.Docker != "" {
		port := t.DockerPort
		if port == 0 {
			port = 5432
		}
		// inside the container the server is on its own port; the env goes in with -e NAME (values from ours)
		env[0], env[1] = "PGHOST=127.0.0.1", "PGPORT="+strconv.Itoa(port)
		dargs := []string{"exec", "-i"}
		for _, e := range env {
			dargs = append(dargs, "-e", e[:strings.IndexByte(e, '=')])
		}
		dargs = append(append(dargs, t.Docker, tool), args...)
		cmd = exec.CommandContext(ctx, "docker", dargs...)
	} else {
		cmd = exec.CommandContext(ctx, tool, args...)
	}
	cmd.Env = append(os.Environ(), env...)
	hideWindow(cmd)
	return cmd, nil
}

// Dump writes `pg_dump -Fc` of the database at dsn to w.
func (t Tools) DumpTo(ctx context.Context, dsn string, w io.Writer) error {
	cmd, err := t.command(ctx, t.Dump, dsn, "--format=custom", "--compress=6", "--no-owner", "--no-privileges")
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_dump: %v: %s", err, tail(stderr.String()))
	}
	return nil
}

// List is `pg_restore --list` of a dump: the number of entries in its table of contents (the read-back check).
func (t Tools) List(ctx context.Context, file string) (int, error) {
	var cmd *exec.Cmd
	if t.Docker != "" {
		cmd = exec.CommandContext(ctx, "docker", "exec", "-i", t.Docker, "pg_restore", "--list")
		f, err := os.Open(file)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		cmd.Stdin = f
	} else {
		cmd = exec.CommandContext(ctx, t.Restore, "--list", file)
	}
	hideWindow(cmd)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("pg_restore --list: %v: %s", err, tail(stderr.String()))
	}
	n := 0
	for _, l := range strings.Split(out.String(), "\n") {
		if l != "" && !strings.HasPrefix(l, ";") {
			n++
		}
	}
	if n == 0 {
		return 0, fmt.Errorf("pg_restore --list: the dump is empty")
	}
	return n, nil
}

// RestoreFrom loads a dump into the (empty) database at dsn.
func (t Tools) RestoreFrom(ctx context.Context, dsn, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd, err := t.command(ctx, t.Restore, dsn, "--no-owner", "--no-privileges", "--exit-on-error", "--dbname="+mustDB(dsn))
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = f, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_restore: %v: %s", err, tail(stderr.String()))
	}
	return nil
}

func mustDB(dsn string) string {
	c, _ := parseDSN(dsn)
	return c.db
}

var versionRe = regexp.MustCompile(`(\d+)(?:\.(\d+))?`)

// ToolMajor is the tool's major version (pg_dump --version).
func (t Tools) ToolMajor(ctx context.Context) (int, error) {
	var cmd *exec.Cmd
	if t.Docker != "" {
		cmd = exec.CommandContext(ctx, "docker", "exec", t.Docker, "pg_dump", "--version")
	} else {
		cmd = exec.CommandContext(ctx, t.Dump, "--version")
	}
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("pg_dump --version: %v", err)
	}
	m := versionRe.FindStringSubmatch(string(out))
	if m == nil {
		return 0, fmt.Errorf("pg_dump --version: %q", out)
	}
	return strconv.Atoi(m[1])
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 600 {
		s = "…" + s[len(s)-600:]
	}
	return s
}

// MatchServer makes the tools match the server's major version. A newer pg_dump writes settings an older server
// rejects on restore (PostgreSQL 17's dumps set transaction_timeout, which 16 doesn't know), and an older one
// can't dump a newer server. When the tools on PATH differ, the server version's own client tools are looked
// for where packages put them; failing that, it refuses with what to install. Docker tools are the server's own.
func (t *Tools) MatchServer(ctx context.Context, dsn string) error {
	if t.Docker != "" {
		return nil
	}
	major, err := t.ToolMajor(ctx)
	if err != nil {
		return err
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	var num int
	err = c.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&num)
	c.Close(ctx)
	if err != nil {
		return err
	}
	server := num / 10000
	if server == major {
		return nil
	}
	for _, dir := range serverToolDirs(server) {
		d, r := filepath.Join(dir, paths.Exe("pg_dump")), filepath.Join(dir, paths.Exe("pg_restore"))
		if _, err := os.Stat(d); err != nil {
			continue
		}
		if _, err := os.Stat(r); err != nil {
			continue
		}
		t.Dump, t.Restore = d, r
		return nil
	}
	if major > server {
		return fmt.Errorf("pg_dump %d is newer than the server (%d): a dump it makes can't be restored into this server; "+
			"install the PostgreSQL %d client tools, or set DIXIE_PG_DUMP and DIXIE_PG_RESTORE (or DIXIE_PG_DOCKER)", major, server, server)
	}
	return fmt.Errorf("pg_dump %d is older than the server (%d): use the server's own tools (DIXIE_PG_DUMP, or DIXIE_PG_DOCKER)", major, server)
}

// serverToolDirs are where packages install a given major version's client tools.
var serverToolDirs = func(major int) []string {
	v := strconv.Itoa(major)
	return []string{
		"/usr/lib/postgresql/" + v + "/bin",          // Debian, Ubuntu
		"/usr/pgsql-" + v + "/bin",                   // RHEL, Fedora (PGDG)
		"/opt/homebrew/opt/postgresql@" + v + "/bin", // Homebrew, Apple Silicon
		"/usr/local/opt/postgresql@" + v + "/bin",    // Homebrew, Intel
		`C:\Program Files\PostgreSQL\` + v + `\bin`,  // EDB installer
	}
}
