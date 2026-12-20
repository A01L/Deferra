// Package scheduler fires jobs at their time and delivers them over HTTP.
package scheduler

import (
	"container/heap"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/A01L/Deferra/internal/config"
	"github.com/A01L/Deferra/internal/cron"
	"github.com/A01L/Deferra/internal/ids"
	"github.com/A01L/Deferra/internal/job"
	"github.com/A01L/Deferra/internal/store"
)

// ErrConflict means the job is in a state that does not allow the operation.
var ErrConflict = errors.New("conflict")

// ConflictError carries a message for HTTP 409.
type ConflictError struct{ Msg string }

func (e *ConflictError) Error() string { return e.Msg }
func (e *ConflictError) Unwrap() error { return ErrConflict }

// Scheduler owns the in-memory timer queue and the worker pool.
type Scheduler struct {
	cfg   *config.Config
	st    *store.Store
	log   *slog.Logger
	deliv *deliverer

	mu      sync.Mutex
	q       queue
	planned map[string]int64 // id -> version currently planned
	wake    chan struct{}
	work    chan entry

	running  sync.WaitGroup
	stopping atomic.Bool
	started  time.Time

	Delivered atomic.Int64 // attempts that reached the target
	Errors    atomic.Int64 // attempts that failed (network/timeout/5xx-retry)
}

type entry struct {
	at      time.Time
	id      string
	version int64
}

type queue []entry

func (q queue) Len() int           { return len(q) }
func (q queue) Less(i, j int) bool { return q[i].at.Before(q[j].at) }
func (q queue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *queue) Push(x any)        { *q = append(*q, x.(entry)) }
func (q *queue) Pop() any          { o := *q; n := len(o); e := o[n-1]; *q = o[:n-1]; return e }
func (q queue) peek() (entry, bool) {
	if len(q) == 0 {
		return entry{}, false
	}
	return q[0], true
}

// New creates a scheduler. Call Start to run it.
func New(cfg *config.Config, st *store.Store, log *slog.Logger, version string) *Scheduler {
	return &Scheduler{
		cfg:     cfg,
		st:      st,
		log:     log,
		deliv:   newDeliverer(cfg, version),
		planned: map[string]int64{},
		wake:    make(chan struct{}, 1),
		work:    make(chan entry),
	}
}

// Started returns when the scheduler started.
func (s *Scheduler) Started() time.Time { return s.started }

// Planned returns how many jobs are waiting in the timer queue.
func (s *Scheduler) Planned() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.planned)
}

// Start recovers jobs from disk and starts the loop and workers. It returns when ctx is done
// and all in-flight deliveries have finished (or were put back into the queue).
func (s *Scheduler) Start(ctx context.Context) error {
	s.started = time.Now()
	if err := s.recover(); err != nil {
		return err
	}
	wctx, cancelWorkers := context.WithCancel(context.Background())
	for i := 0; i < s.cfg.Workers; i++ {
		s.running.Add(1)
		go s.worker(wctx)
	}
	go s.housekeeping(ctx)
	s.loop(ctx)
	// Shutting down: give in-flight deliveries a moment, then cancel them.
	s.stopping.Store(true)
	close(s.work)
	done := make(chan struct{})
	go func() { s.running.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		cancelWorkers()
		<-done
	}
	cancelWorkers()
	return nil
}

// recover loads pending jobs after a (re)start.
func (s *Scheduler) recover() error {
	now := time.Now().UTC()
	var fix []string
	var plan []*job.Job
	err := s.st.Each(func(j *job.Job) {
		switch {
		case j.Status == job.StatusRunning:
			fix = append(fix, j.ID)
		case job.Pending(j.Status):
			if j.RunAt.Before(now) && s.cfg.MissedPolicy == "skip" {
				fix = append(fix, j.ID)
			} else {
				plan = append(plan, j)
			}
		}
	})
	if err != nil {
		return err
	}
	for _, id := range fix {
		j, err := s.st.Update(id, func(j *job.Job) error {
			if j.Status == job.StatusRunning {
				// Interrupted mid-delivery (crash or kill): deliver again (at-least-once).
				if j.Attempt > 1 {
					j.Status = job.StatusRetrying
				} else {
					j.Status = job.StatusScheduled
				}
				j.Attempt--
				if j.Attempt < 0 {
					j.Attempt = 0
				}
				j.RunAt = now
				return nil
			}
			// missed_policy = skip
			if j.Cron != "" {
				if next := nextCron(j, now); !next.IsZero() {
					j.RunAt = next
					j.LastError = "missed runs skipped while the service was down"
					return nil
				}
			}
			j.Status = job.StatusFailed
			j.LastError = "missed while the service was down (missed_policy = skip)"
			t := now
			j.FinishedAt = &t
			return nil
		})
		if err == nil && job.Pending(j.Status) {
			plan = append(plan, j)
		}
	}
	for _, j := range plan {
		s.schedule(j)
	}
	s.log.Info("jobs recovered", "pending", len(plan))
	return nil
}

func (s *Scheduler) schedule(j *job.Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !job.Pending(j.Status) {
		delete(s.planned, j.ID)
		return
	}
	s.planned[j.ID] = j.Version
	heap.Push(&s.q, entry{at: j.RunAt, id: j.ID, version: j.Version})
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Scheduler) unschedule(id string) {
	s.mu.Lock()
	delete(s.planned, id)
	s.mu.Unlock()
}

func (s *Scheduler) loop(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		s.mu.Lock()
		var due []entry
		now := time.Now()
		wait := time.Hour
		for {
			e, ok := s.q.peek()
			if !ok {
				break
			}
			if v, planned := s.planned[e.id]; !planned || v != e.version {
				heap.Pop(&s.q) // stale entry (edited or cancelled)
				continue
			}
			if e.at.After(now) {
				wait = e.at.Sub(now)
				break
			}
			heap.Pop(&s.q)
			delete(s.planned, e.id)
			due = append(due, e)
		}
		s.mu.Unlock()

		for _, e := range due {
			select {
			case s.work <- e:
			case <-ctx.Done():
				return
			}
		}
		if len(due) > 0 {
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-timer.C:
		}
	}
}

func (s *Scheduler) worker(ctx context.Context) {
	defer s.running.Done()
	for e := range s.work {
		s.fire(ctx, e)
	}
}

// fire claims the job and delivers it once.
func (s *Scheduler) fire(ctx context.Context, e entry) {
	j, err := s.st.Update(e.id, func(j *job.Job) error {
		if !job.Pending(j.Status) || j.Version != e.version {
			return errSkip
		}
		j.Status = job.StatusRunning
		j.Attempt++
		return nil
	})
	if err != nil {
		if !errors.Is(err, errSkip) && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("claim job", "id", e.id, "err", err)
		}
		return
	}

	res := s.deliv.deliver(ctx, j)
	if s.stopping.Load() && res.ctxCancelled {
		// Service is stopping: put the job back untouched.
		j2, err := s.st.Update(j.ID, func(x *job.Job) error {
			if x.Status == job.StatusRunning {
				x.Attempt--
				if x.Attempt > 0 {
					x.Status = job.StatusRetrying
				} else {
					x.Status = job.StatusScheduled
				}
			}
			return nil
		})
		if err == nil {
			s.schedule(j2)
		}
		return
	}

	now := time.Now().UTC()
	att := job.Attempt{N: j.Attempt, StartedAt: res.started, DurationMs: res.dur.Milliseconds(),
		StatusCode: res.code, Error: res.err, Response: res.body}
	retryable := res.err != "" || (res.code >= 500 && j.RetryOn5xx)
	if retryable {
		s.Errors.Add(1)
	} else {
		s.Delivered.Add(1)
	}

	j2, err := s.st.Update(j.ID, func(x *job.Job) error {
		x.AddAttempt(att)
		x.LastStatus = res.code
		x.LastError = res.err
		if x.Status != job.StatusRunning {
			return nil // cancelled while in flight: keep the cancel
		}
		if retryable && x.Attempt < x.MaxAttempts {
			x.Status = job.StatusRetrying
			x.RunAt = now.Add(s.backoff(x.Attempt))
			return nil
		}
		// This run is over (delivered, or out of attempts).
		x.Runs++
		if x.Cron != "" {
			if next := nextCron(x, now); !next.IsZero() && (x.Until == nil || !next.After(*x.Until)) {
				x.Status = job.StatusScheduled
				x.Attempt = 0
				x.RunAt = next
				return nil
			}
		}
		if retryable {
			x.Status = job.StatusFailed
		} else {
			x.Status = job.StatusDone
		}
		t := now
		x.FinishedAt = &t
		return nil
	})
	if err != nil {
		s.log.Error("save result", "id", j.ID, "err", err)
		return
	}
	lvl := slog.LevelInfo
	if retryable {
		lvl = slog.LevelWarn
	}
	s.log.Log(context.Background(), lvl, "delivery", "id", j.ID, "method", j.Method, "url", j.URL,
		"attempt", att.N, "code", res.code, "ms", att.DurationMs, "err", res.err, "status", j2.Status)
	s.schedule(j2)
}

var errSkip = errors.New("skip")

func (s *Scheduler) backoff(attempt int) time.Duration {
	d := s.cfg.RetryBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= s.cfg.RetryMaxBackoff {
			return s.cfg.RetryMaxBackoff
		}
	}
	if d > s.cfg.RetryMaxBackoff {
		d = s.cfg.RetryMaxBackoff
	}
	return d
}

func nextCron(j *job.Job, after time.Time) time.Time {
	sch, err := cron.Parse(j.Cron)
	if err != nil {
		return time.Time{}
	}
	loc := time.Local
	if j.Timezone != "" {
		if l, err := config.LoadLocation(j.Timezone); err == nil {
			loc = l
		}
	}
	return sch.Next(after.In(loc)).UTC()
}

func (s *Scheduler) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	purge := func() {
		if s.cfg.Retention <= 0 {
			return
		}
		n, err := s.st.Purge(time.Now().Add(-s.cfg.Retention))
		if err != nil {
			s.log.Error("purge", "err", err)
		} else if n > 0 {
			s.log.Info("purged finished jobs", "count", n)
		}
	}
	purge()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			purge()
		}
	}
}

// ---- operations used by the API ----

// Create validates a spec, stores the job and plans it.
func (s *Scheduler) Create(spec *job.Spec) (*job.Job, bool, error) {
	now := time.Now().UTC()
	j := &job.Job{ID: ids.New(), Status: job.StatusScheduled, CreatedAt: now, UpdatedAt: now, Version: 1}
	if err := job.Apply(j, spec, s.cfg, true, now); err != nil {
		return nil, false, err
	}
	if j.Cron != "" && j.Timezone == "" {
		j.Timezone = s.cfg.Loc.String()
	}
	out, dup, err := s.st.Create(j)
	if err != nil {
		return nil, false, err
	}
	if !dup {
		s.schedule(out)
	}
	return out, dup, nil
}

// Edit changes a pending job.
func (s *Scheduler) Edit(id string, spec *job.Spec) (*job.Job, error) {
	now := time.Now().UTC()
	j, err := s.st.Update(id, func(j *job.Job) error {
		if !job.Pending(j.Status) {
			return &ConflictError{"only scheduled or retrying jobs can be edited (status: " + j.Status + ")"}
		}
		if err := job.Apply(j, spec, s.cfg, false, now); err != nil {
			return err
		}
		if spec.MaxAttempts != nil && j.Attempt >= j.MaxAttempts {
			j.Attempt = j.MaxAttempts - 1
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.schedule(j)
	return j, nil
}

// Cancel cancels a job that has not finished.
func (s *Scheduler) Cancel(id string) (*job.Job, error) {
	j, err := s.st.Update(id, func(j *job.Job) error {
		if job.Final(j.Status) {
			return &ConflictError{"job is already " + j.Status}
		}
		j.Status = job.StatusCancelled
		t := time.Now().UTC()
		j.FinishedAt = &t
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.unschedule(id)
	return j, nil
}

// RunNow moves a pending job (or re-queues a finished one) to run immediately.
func (s *Scheduler) RunNow(id string) (*job.Job, error) {
	j, err := s.st.Update(id, func(j *job.Job) error {
		if j.Status == job.StatusRunning {
			return &ConflictError{"job is running right now"}
		}
		if job.Final(j.Status) {
			j.Status = job.StatusScheduled
			j.Attempt = 0
			j.FinishedAt = nil
		}
		j.RunAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.schedule(j)
	return j, nil
}

// Get returns a job.
func (s *Scheduler) Get(id string) (*job.Job, error) { return s.st.Get(id) }

// Store exposes the store for listing.
func (s *Scheduler) Store() *store.Store { return s.st }
