package chronicle

// The scheduled pass (job kind chronicle.cycle, hourly) and "Generate now".

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	// DailyAfterHour: yesterday is built from this local hour (the day's imports are in).
	DailyAfterHour = 1
	catchUpDays    = 3 // days back the cycle fills in after downtime (the older ones without the model)
	weeksBack      = 4 // weekly rollups the cycle catches up on
	monthsBack     = 2
	statesPerCycle = 2
	// MaxGenerateDays is the most days "Generate now" goes back.
	MaxGenerateDays = 30
)

// SwitchKey is the setting that stops the scheduled pass ("off").
const SwitchKey = "chronicle_schedule"

// CycleResult counts what a pass did.
type CycleResult struct {
	Days, Weeks, Months, States int
	ModelCalls                  int
	Notes                       []string
}

// Summary is the pass in one line.
func (r CycleResult) Summary() string {
	s := fmt.Sprintf("chronicle: %d day(s), %d week(s), %d month(s), %d state paragraph(s)", r.Days, r.Weeks, r.Months, r.States)
	if len(r.Notes) > 0 {
		s += "; " + strings.Join(r.Notes, "; ")
	}
	return s
}

func addNote(notes []string, n string) []string {
	for _, x := range notes {
		if x == n {
			return notes
		}
	}
	return append(notes, n)
}

// Cycle is one scheduled pass at now: per scope, yesterday (with the model) and the two days before it (without,
// when they were missed), the weekly and monthly rollups that are due, then a few stale state paragraphs. Each
// unit runs once (chronicle_runs).
func Cycle(ctx context.Context, q Querier, o Options, m Model, now time.Time) (CycleResult, error) {
	var r CycleResult
	if _, err := AreaScope(ctx, q); err != nil {
		return r, err
	}
	scopes, err := Scopes(ctx, q)
	if err != nil {
		return r, err
	}
	if m == nil {
		r.Notes = append(r.Notes, NoModelNote)
	}
	today := dayStart(now)
	for _, s := range scopes {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		if now.Hour() >= DailyAfterHour {
			for back := 1; back <= catchUpDays; back++ {
				res, err := Daily(ctx, q, s, o, today.AddDate(0, 0, -back), m, back == 1)
				if err != nil {
					r.Notes = addNote(r.Notes, s.Label+": "+cut(err.Error(), 160))
					continue
				}
				if !res.Skipped {
					r.Days++
					if res.Model != "" {
						r.ModelCalls++
					}
				}
			}
		}
		for w := 1; w <= weeksBack; w++ {
			ok, err := Weekly(ctx, q, s, m, WeekStart(today).AddDate(0, 0, -7*w))
			if err != nil {
				r.Notes = addNote(r.Notes, s.Label+": "+cut(err.Error(), 160))
			}
			if ok {
				r.Weeks++
				r.ModelCalls++
				if done, _ := RefreshState(ctx, q, s, m); done {
					r.States++
					r.ModelCalls++
				}
			}
		}
		for mo := 1; mo <= monthsBack; mo++ {
			ok, err := Monthly(ctx, q, s, m, MonthStart(today).AddDate(0, -mo, 0))
			if err != nil {
				r.Notes = addNote(r.Notes, s.Label+": "+cut(err.Error(), 160))
			}
			if ok {
				r.Months++
				r.ModelCalls++
			}
		}
	}
	if m != nil {
		stale, err := StaleStates(ctx, q)
		if err != nil {
			return r, err
		}
		for i, id := range stale {
			if i == statesPerCycle {
				break
			}
			s, err := GetScope(ctx, q, id)
			if err != nil || s == nil {
				continue
			}
			ok, err := RefreshState(ctx, q, s, m)
			if err != nil {
				r.Notes = addNote(r.Notes, s.Label+": state: "+cut(err.Error(), 160))
			}
			if ok {
				r.States++
				r.ModelCalls++
			}
		}
	}
	return r, nil
}

// Generate builds the scope's last days (oldest first, yesterday last), with the model on each day it has not
// had it, then refreshes the state paragraph. days is capped at MaxGenerateDays.
func Generate(ctx context.Context, q Querier, s *Scope, o Options, m Model, days int, now time.Time, say func(string)) (CycleResult, error) {
	var r CycleResult
	days = min(max(days, 1), MaxGenerateDays)
	if m == nil {
		r.Notes = append(r.Notes, NoModelNote)
	}
	today := dayStart(now)
	for back := days; back >= 1; back-- {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		day := today.AddDate(0, 0, -back)
		res, err := Daily(ctx, q, s, o, day, m, true)
		if err != nil {
			return r, err
		}
		if res.Skipped {
			continue
		}
		r.Days++
		if res.Model != "" {
			r.ModelCalls++
		}
		if say != nil {
			note := ""
			if res.Note != "" {
				note = " (" + res.Note + ")"
			}
			say(fmt.Sprintf("%s %s: %d item(s), %d new, %d already there%s", s.Label, day.Format(time.DateOnly), res.Items,
				res.Created, res.Deduped, note))
		}
	}
	if m != nil {
		ok, err := RefreshState(ctx, q, s, m)
		if err != nil {
			r.Notes = append(r.Notes, "state: "+cut(err.Error(), 160))
		}
		if ok {
			r.States++
			r.ModelCalls++
		}
	}
	return r, nil
}

// GenerateEstimate is how many model calls Generate would make for days back (one per day still without its
// model pass, plus the state paragraph).
func GenerateEstimate(ctx context.Context, q Querier, s *Scope, days int, now time.Time) int {
	days = min(max(days, 1), MaxGenerateDays)
	today := dayStart(now)
	n := 0
	for back := days; back >= 1; back-- {
		if !DoneFor(ctx, q, s.ID, "daily", today.AddDate(0, 0, -back), true) {
			n++
		}
	}
	return n + 1
}
