package localmodels

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Job is one download (or other long model task) the pages show progress for.
type Job struct {
	Name   string    `json:"name"`
	Label  string    `json:"label"`
	Done   int64     `json:"done"`
	Total  int64     `json:"total"`
	Status string    `json:"status"` // queued, downloading, done, failed: ...
	At     time.Time `json:"at"`
}

// Active reports whether the job is still to finish.
func (j Job) Active() bool { return j.Status == "queued" || j.Status == "downloading" }

// JobQueue runs jobs one at a time (they share the disk and the line) and keeps their progress, for the setup
// wizard and System > Models alike.
type JobQueue struct {
	mu   sync.Mutex
	jobs map[string]*Job
	run  sync.Mutex
}

// Downloads is the process's queue.
var Downloads = &JobQueue{}

// Start queues fn under name unless that job is queued or running already (false then). fn's context reports
// download progress (WithProgress).
func (q *JobQueue) Start(name, label string, size int64, fn func(ctx context.Context) error) bool {
	q.mu.Lock()
	if q.jobs == nil {
		q.jobs = map[string]*Job{}
	}
	if j := q.jobs[name]; j != nil && j.Active() {
		q.mu.Unlock()
		return false
	}
	j := &Job{Name: name, Label: label, Total: size, Status: "queued", At: time.Now()}
	q.jobs[name] = j
	q.mu.Unlock()
	go func() {
		q.run.Lock()
		defer q.run.Unlock()
		ctx := WithProgress(context.Background(), func(_ string, done, total int64) {
			q.mu.Lock()
			j.Status, j.Done = "downloading", done
			if total > 0 {
				j.Total = total
			}
			q.mu.Unlock()
		})
		q.mu.Lock()
		j.Status = "downloading"
		q.mu.Unlock()
		err := fn(ctx)
		q.mu.Lock()
		if err != nil {
			j.Status = "failed: " + err.Error()
		} else {
			j.Status, j.Done = "done", j.Total
		}
		j.At = time.Now()
		q.mu.Unlock()
	}()
	return true
}

// List is every job, newest first.
func (q *JobQueue) List() []Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Job, 0, len(q.jobs))
	for _, j := range q.jobs {
		out = append(out, *j)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].At.After(out[k].At) })
	return out
}

// Get is one job by name.
func (q *JobQueue) Get(name string) (Job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if j := q.jobs[name]; j != nil {
		return *j, true
	}
	return Job{}, false
}

// Busy reports whether any job is queued or running.
func (q *JobQueue) Busy() bool {
	for _, j := range q.List() {
		if j.Active() {
			return true
		}
	}
	return false
}
