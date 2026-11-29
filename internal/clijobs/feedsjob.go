package clijobs

// Job feeds.check (scheduled every 10 minutes by jobs.Default): the feeds that are due checked for new files,
// which are downloaded, imported and processed (jobs_runner.run_feeds_check over feeds.check, here watchCheck).

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"dixie/internal/jobs"
)

// FeedsCheckJob is the Go executor's handler for kind feeds.check.
func FeedsCheckJob(s Setup) jobs.Handler {
	return func(ctx context.Context, _ json.RawMessage) (any, error) {
		env := s.env()
		return FeedsCheck(context.WithoutCancel(ctx), env)
	}
}

// FeedsCheck is run_feeds_check: the due feeds checked; the lines are kept (the last 20) instead of shown as
// progress, and the result lists the feeds that found something or failed.
func FeedsCheck(ctx context.Context, env *Env) (map[string]any, error) {
	var mu sync.Mutex
	var lines []string
	q := *env
	env = &q
	env.say = func(m string) {
		mu.Lock()
		lines = append(lines, m)
		mu.Unlock()
	}
	got, err := env.watchCheck(ctx, nil, true, false)
	if err != nil {
		return nil, err
	}
	res, _ := got.([]any)
	news := []any{}
	var parts []string
	for _, r := range res {
		d, _ := r.(jdict)
		if !jTruthy(d.g("new")) && !jTruthy(d.g("error")) {
			continue
		}
		news = append(news, d)
		what := d.g("report")
		if !jTruthy(what) {
			what = d.g("error")
		}
		parts = append(parts, jStr(d.g("feed"))+": "+jStr(what))
	}
	summary := strings.Join(parts, "; ")
	if summary == "" {
		summary = "nothing new"
	}
	mu.Lock()
	log := append([]string{}, lines[max(0, len(lines)-20):]...)
	mu.Unlock()
	return map[string]any{"feeds": len(res), "new_or_failed": news, "summary": summary, "log": log}, nil
}
