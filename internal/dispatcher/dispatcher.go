package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

var ErrJobNotFound = errors.New("dispatcher: job not found")

type JobStatus string

const (
	JobRunning   JobStatus = "Running"
	JobCompleted JobStatus = "Completed"
	JobFailed    JobStatus = "Failed"
	JobCancelled JobStatus = "Cancelled"
)

func (s JobStatus) IsTerminal() bool {
	return s == JobCompleted || s == JobFailed || s == JobCancelled
}

type ToolCaller interface {
	CallTool(ctx context.Context, serverURL, toolName string, args map[string]any) (mcpclient.ToolCallResult, error)
}

type CallRequest struct {
	Server    string
	ServerURL string
	AuthToken string
	ToolName  string
	Arguments map[string]any
	Workspace string
}

type JobSnapshot struct {
	ID           string    `json:"job_id"`
	OwnerSession string    `json:"owner_session,omitempty"`
	Server       string    `json:"server"`
	ToolName     string    `json:"tool_name"`
	Workspace    string    `json:"workspace,omitempty"`
	Status       JobStatus `json:"status"`
	ExitCode     int       `json:"exit_code"`
	Output       string    `json:"output,omitempty"`
	Error        string    `json:"error,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at,omitempty"`
}

// KeyedMutex provides per-key mutual exclusion with context cancellation and ref-counted cleanup.
type KeyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
}

type keyedLockEntry struct {
	ch   chan struct{}
	refs int
}

func NewKeyedMutex() *KeyedMutex {
	return &KeyedMutex{locks: make(map[string]*keyedLockEntry)}
}

func (km *KeyedMutex) Lock(ctx context.Context, key string) (func(), error) {
	km.mu.Lock()
	entry, ok := km.locks[key]
	if !ok {
		entry = &keyedLockEntry{ch: make(chan struct{}, 1)}
		km.locks[key] = entry
	}
	entry.refs++
	km.mu.Unlock()

	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			km.mu.Lock()
			entry.refs--
			if entry.refs == 0 {
				delete(km.locks, key)
			}
			km.mu.Unlock()
		}, nil
	case <-ctx.Done():
		km.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(km.locks, key)
		}
		km.mu.Unlock()
		return nil, ctx.Err()
	}
}

type jobEntry struct {
	mu       sync.Mutex
	snap     JobSnapshot
	cancel   context.CancelFunc
	doneCh   chan struct{}
	doneOnce sync.Once
}

func (j *jobEntry) snapshot() JobSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.snap
}

func (j *jobEntry) finish(status JobStatus, exitCode int, output, errMsg string) {
	j.mu.Lock()
	// Quint INV: terminalJobImmutable
	if j.snap.Status.IsTerminal() {
		j.mu.Unlock()
		return
	}
	j.snap.Status = status
	j.snap.ExitCode = exitCode
	j.snap.Output = output
	j.snap.Error = errMsg
	j.snap.FinishedAt = time.Now()
	j.mu.Unlock()

	j.doneOnce.Do(func() { close(j.doneCh) })
}

type Dispatcher struct {
	caller    ToolCaller
	keyedLock *KeyedMutex
	retention time.Duration

	mu      sync.RWMutex
	jobs    map[string]*jobEntry
	nextJob atomic.Uint64
}

func New(caller ToolCaller, retention time.Duration) *Dispatcher {
	if retention <= 0 {
		retention = time.Hour
	}
	return &Dispatcher{
		caller:    caller,
		keyedLock: NewKeyedMutex(),
		retention: retention,
		jobs:      make(map[string]*jobEntry),
	}
}

func (d *Dispatcher) RunSync(ctx context.Context, req CallRequest) (mcpclient.ToolCallResult, error) {
	if req.Workspace != "" {
		unlock, err := d.keyedLock.Lock(ctx, req.Server+":"+req.Workspace)
		if err != nil {
			return mcpclient.ToolCallResult{}, err
		}
		defer unlock()
	}
	ctx = registry.WithBackendAuthToken(ctx, req.AuthToken)
	return d.caller.CallTool(ctx, req.ServerURL, req.ToolName, req.Arguments)
}

func (d *Dispatcher) SubmitAsync(ownerSession string, req CallRequest) JobSnapshot {
	id := fmt.Sprintf("job-%d", d.nextJob.Add(1))
	jobCtx, cancel := context.WithCancel(context.Background())

	entry := &jobEntry{
		snap: JobSnapshot{
			ID:           id,
			OwnerSession: ownerSession,
			Server:       req.Server,
			ToolName:     req.ToolName,
			Workspace:    req.Workspace,
			Status:       JobRunning,
			ExitCode:     -1,
			StartedAt:    time.Now(),
		},
		cancel: cancel,
		doneCh: make(chan struct{}),
	}

	d.mu.Lock()
	d.jobs[id] = entry
	d.mu.Unlock()

	go func() {
		defer cancel()
		res, err := d.RunSync(jobCtx, req)
		if err != nil {
			if errors.Is(err, context.Canceled) || jobCtx.Err() != nil {
				entry.finish(JobCancelled, 130, res.Text, "cancelled")
				return
			}
			entry.finish(JobFailed, 1, res.Text, err.Error())
			return
		}
		if res.IsError {
			entry.finish(JobFailed, 1, res.Text, res.Text)
			return
		}
		entry.finish(JobCompleted, 0, res.Text, "")
	}()

	return entry.snapshot()
}

func (d *Dispatcher) Wait(ctx context.Context, jobID string, timeout time.Duration) (JobSnapshot, bool, error) {
	d.mu.RLock()
	entry, ok := d.jobs[jobID]
	d.mu.RUnlock()
	if !ok {
		return JobSnapshot{}, false, ErrJobNotFound
	}

	snap := entry.snapshot()
	if snap.Status.IsTerminal() {
		return snap, true, nil
	}

	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-entry.doneCh:
		return entry.snapshot(), true, nil
	case <-timer.C:
		s := entry.snapshot()
		return s, s.Status.IsTerminal(), nil
	case <-ctx.Done():
		s := entry.snapshot()
		return s, s.Status.IsTerminal(), ctx.Err()
	}
}

func (d *Dispatcher) Kill(jobID string) (JobSnapshot, error) {
	d.mu.RLock()
	entry, ok := d.jobs[jobID]
	d.mu.RUnlock()
	if !ok {
		return JobSnapshot{}, ErrJobNotFound
	}

	entry.mu.Lock()
	isTerm := entry.snap.Status.IsTerminal()
	cancel := entry.cancel
	entry.mu.Unlock()

	if !isTerm {
		cancel()
		entry.finish(JobCancelled, 130, "", "cancelled by kill")
	}
	return entry.snapshot(), nil
}

func (d *Dispatcher) GetJob(jobID string) (JobSnapshot, bool) {
	d.mu.RLock()
	entry, ok := d.jobs[jobID]
	d.mu.RUnlock()
	if !ok {
		return JobSnapshot{}, false
	}
	return entry.snapshot(), true
}

func (d *Dispatcher) ListJobs() []JobSnapshot {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]JobSnapshot, 0, len(d.jobs))
	for _, e := range d.jobs {
		out = append(out, e.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (d *Dispatcher) SweepExpiredJobs() {
	cutoff := time.Now().Add(-d.retention)
	d.mu.Lock()
	for id, e := range d.jobs {
		s := e.snapshot()
		if s.Status.IsTerminal() && !s.FinishedAt.IsZero() && s.FinishedAt.Before(cutoff) {
			delete(d.jobs, id)
		}
	}
	d.mu.Unlock()
}
