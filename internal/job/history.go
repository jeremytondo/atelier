package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"golang.org/x/sys/unix"
)

// A result must explicitly opt into history. Diagnostic strings can include
// arbitrary subprocess output, even when embedded in a structured reply.
type HistoricalResult interface {
	HistoryResult() any
}

// history is owned by Engine.mu. Only sanitized snapshots enter records.
// Rewrite the bounded set atomically so admission, completion and eviction
// never expose a half-written record after a crash.
type history struct {
	path, hostID string
	records      map[string]Snapshot
	warn         func(error)
	expiry       *time.Timer
	lock         *os.File
}

// Restore runs after acquiring the private socket and before serving calls.
// Failure prevents overwriting unreadable history or claiming it is empty.
func (e *Engine) Restore(path, hostID string, warn func(error)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := &history{path: path, hostID: hostID, warn: warn}
	// The socket can be overridden independently of the state directory.
	// Lock a stable sibling because saving history replaces its inode.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err == nil {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err != nil {
			lock.Close()
			if errors.Is(err, unix.EWOULDBLOCK) {
				return errors.New("another Atelier server owns this user's job history. Stop it before starting another server or use a separate state directory")
			}
		} else {
			h.lock = lock
		}
	}
	e.history = h
	if err != nil {
		warn(fmt.Errorf("locking job history: %w", err))
		return nil // Keep diagnostics available, without reading or writing history.
	}
	snaps, err := h.read()
	if err != nil {
		warn(err)
		return nil
	}
	h.records = make(map[string]Snapshot)
	ctx, cancel := context.WithTimeout(e.ctx, verificationTimeout)
	defer cancel()
	recovered := false
	for _, s := range snaps {
		s.LogsUnavailable = true
		if !s.Done() {
			e.recoverJob(ctx, &s)
			recovered = true
		}
		o := &Job{e: e, snap: s, done: make(chan struct{}), cancel: func() {}}
		close(o.done)
		e.jobs[s.JobID] = o
		e.order = append(e.order, o)
		h.records[s.JobID] = s
	}
	slices.SortStableFunc(e.order, func(a, b *Job) int { return a.snap.StartedAt.Compare(b.snap.StartedAt) })
	e.prune(recovered)
	return nil
}

func (h *history) read() ([]Snapshot, error) {
	st, err := os.Lstat(h.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("job history must be a private regular file")
	}
	b, err := os.ReadFile(h.path)
	if err != nil {
		return nil, err
	}
	var list []Snapshot
	if err = json.Unmarshal(b, &list); err != nil || list == nil {
		return nil, fmt.Errorf("invalid job history")
	}
	seen := map[string]bool{}
	for _, s := range list {
		if s.HostID != h.hostID || s.JobID == "" || seen[s.JobID] || s.Kind == "" || s.Kind == "service.logs" || s.StartedAt.IsZero() || !slices.Contains(States, s.State) || s.Done() != (s.EndedAt != nil) {
			return nil, fmt.Errorf("invalid job history or different host identity")
		}
		seen[s.JobID] = true
	}
	return list, nil
}

const interruptedReason = "server stopped before the outcome could be verified"

func (s *Snapshot) unknown(now time.Time, reason string) {
	s.State = Unknown
	s.EndedAt = new(now.UTC())
	s.Error = &Error{Code: rpc.CodeUnavailable, Message: reason}
}

func UnavailableHistory() error {
	return rpc.NewError(rpc.CodeUnavailable, "private job history unavailable. Check local server logs and the history recovery steps in docs/setup.md before making changes")
}

func (e *Engine) admit(s Snapshot) error {
	h := e.history
	if h == nil || s.Kind == "service.logs" {
		return nil
	}
	if h.records == nil {
		return UnavailableHistory()
	}
	previous, exists := h.records[s.JobID]
	h.records[s.JobID] = s
	if err := h.save(); err != nil {
		if exists {
			h.records[s.JobID] = previous
		} else {
			delete(h.records, s.JobID)
		}
		h.warn(err)
		if exists {
			return rpc.NewError(rpc.CodeUnavailable, "cannot save verification evidence. The restart was withheld. Check the job result and current state for earlier changes")
		}
		return rpc.NewError(rpc.CodeUnavailable, "cannot save private job history. No change started")
	}
	return nil
}

// The history lock, held under e.mu, grants write ownership until Wait
// releases it. A shutdown racing a decided outcome must not skip its save.
func (e *Engine) flush() {
	h := e.history
	if h == nil || h.lock == nil || h.records == nil {
		return
	}
	if err := h.save(); err != nil {
		h.warn(err)
	}
}

// save syncs both the replacement and the directory containing its name.
func (h *history) save() error {
	list := make([]Snapshot, 0, len(h.records))
	for _, s := range h.records {
		list = append(list, s)
	}
	slices.SortFunc(list, func(a, b Snapshot) int { return a.StartedAt.Compare(b.StartedAt) })
	dir := filepath.Dir(h.path)
	f, err := os.CreateTemp(dir, ".jobs-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(list); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), h.path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Checkpoint replaces the structured result while a job runs. Callers
// must stop before sending a change if this write-ahead save fails.
func (o *Job) Checkpoint(result HistoricalResult) error {
	data, err := json.Marshal(result.HistoryResult())
	if err != nil {
		return err
	}
	e := o.e
	e.mu.Lock()
	defer e.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	if e.history == nil || e.history.lock == nil || e.history.records == nil || o.snap.State != Running {
		return UnavailableHistory()
	}
	s := e.history.records[o.ID()]
	s.Result = data
	if err := e.admit(s); err != nil {
		return err
	}
	o.snap.Result, o.historical = data, data
	return nil
}
