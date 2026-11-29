package clijobs

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"dixie/internal/jobs"
)

func TestRunInlineKeepsAJobRow(t *testing.T) {
	d := newDB(t)
	s := Setup{Pool: d.Pool, Workspace: d.WS, Repo: repoDir(), DSN: d.DSN}
	if err := RunInline(context.Background(), s, []string{"refcounts"}); err != nil {
		t.Fatal(err)
	}
	var status string
	var args, res, progress []byte
	d.Pool.QueryRow(context.Background(), "SELECT status, args, result, progress FROM jobs").Scan(&status, &args, &res, &progress)
	var r struct {
		Summary string
		Command []string
		Result  []map[string]any
	}
	json.Unmarshal(res, &r)
	var p struct{ Lines []string }
	json.Unmarshal(progress, &p)
	if status != "done" || !strings.Contains(string(args), `"runner": "go"`) || len(r.Result) < 30 ||
		r.Command[0] != "refcounts" || len(p.Lines) != 2 || r.Summary != p.Lines[1] {
		t.Fatalf("job: %s %s %+v %v", status, args, r, p.Lines)
	}
	// a failing command fails its row, with Python's error text
	err := RunInline(context.Background(), s, []string{"timeline"})
	if err == nil || err.Error() != "ValueError: dixie timeline: the following arguments are required: entity" {
		t.Fatalf("error: %v", err)
	}
}

func TestHandlerRunsQueuedGoJobs(t *testing.T) {
	d := newDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := jobs.Queue{Pool: d.Pool}
	s := Setup{Pool: d.Pool, Workspace: d.WS, Repo: repoDir(), DSN: d.DSN}
	go q.Execute(ctx, map[string]jobs.Handler{"cli": Handler(s)})
	id, _ := q.Enqueue(ctx, "cli", map[string]any{"argv": []string{"refcounts"}, "runner": "go"}, "test", false)
	// a job queued without the mark (older ones, anything that bypasses Route) stays with the Python runner
	var py int64
	d.Pool.QueryRow(ctx, `INSERT INTO jobs(kind, args, created_by) VALUES('cli', '{"argv": ["refcounts"]}', 'test') RETURNING id`).Scan(&py)
	deadline := time.Now().Add(30 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		d.Pool.QueryRow(ctx, "SELECT status FROM jobs WHERE id=$1", id).Scan(&status)
		if status == "done" || status == "failed" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	var progress []byte
	var pyStatus string
	d.Pool.QueryRow(ctx, "SELECT progress FROM jobs WHERE id=$1", id).Scan(&progress)
	d.Pool.QueryRow(ctx, "SELECT status FROM jobs WHERE id=$1", py).Scan(&pyStatus)
	if status != "done" || !strings.Contains(string(progress), "reference figure(s) loaded") || pyStatus != "queued" {
		t.Fatalf("go job %s, progress %s; python's job %s", status, progress, pyStatus)
	}
}

// TestArgErrorsMatchPython: bad command lines fail with the text the Python runner records.
func TestArgErrorsMatchPython(t *testing.T) {
	py := venvPython(t)
	cases := [][]string{{"events", "--show", "x"}, {"events", "--sh"}, {"events", "--foo"}, {"events", "x"},
		{"claims", "--list", "zz"}, {"timeline"}, {"retellings", "--event", "a"}, {"backup", "--keep", "--list"},
		{"timeline", "a", "b"}, {"geocode", "--re"}, {"disputes", "--show", "1.5"}, {"refcounts", "--list=3"},
		{"graph-audit", "--limit", "x"}}
	in, _ := json.Marshal(cases)
	cmd := exec.Command(py, "-c", `
import argparse, json, sys
from dixie import cli
class P(argparse.ArgumentParser):
    def error(self, m): raise ValueError(f"{self.prog}: {m}")
out = []
for argv in json.loads(sys.stdin.read()):
    try:
        cli.build_parser(P).parse_args(argv); out.append("")
    except ValueError as e:
        out.append(f"ValueError: {e}")
print(json.dumps(out))
`)
	cmd.Dir = repoDir()
	cmd.Stdin = strings.NewReader(string(in))
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	json.Unmarshal(b, &want)
	for i, argv := range cases {
		if commands[argv[0]] == nil {
			continue // not ported (yet)
		}
		_, err := Run(context.Background(), &Env{}, argv)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if want[i] == "" {
			continue // parses in Python: Go would go on to run it
		}
		if got != want[i] {
			t.Errorf("%v:\n py %s\n go %s", argv, want[i], got)
		}
	}
}

func TestRoute(t *testing.T) {
	for argv, goes := range map[string]bool{"events": true, "events --show 5": true, "events --review": true,
		"events --rev": true, "backup": true, "backup --restore f --yes": true, "geocode -c X --redo": true,
		"refcounts --list": true, "import /x": true, "sightings -c X": true, "sightings --export f.csv": true,
		"sightings --stats year": true, "sightings --reprocess 1,2 --reread": true, "process -c X": true, "graph -c X": true,
		"books http://x": true, "research topic": true, "families --assign": true, "catalog bluebook": true, "news refresh": true, "nosuch": false, "": false,
		"events --show x": true} {
		if got := Route(PyFields(argv)); got != goes {
			t.Errorf("Route(%q) = %v", argv, got)
		}
	}
}
