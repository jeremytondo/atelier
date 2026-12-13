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
}

// Restore runs after acquiring the private socket and before serving calls.
// Failure leaves reads available but prevents overwriting unreadable history.
func (e *Engine) Restore(path, hostID string, warn func(error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := &history{path: path, hostID: hostID, warn: warn}
	e.history = h
	snaps, err := h.read()
	if err != nil {
		warn(err)
		return
	}
	h.records = make(map[string]Snapshot)
	ctx, cancel := context.WithTimeout(e.ctx, verificationTimeout)
	defer cancel()
	for _, s := range snaps {
		s.LogsUnavailable = true
		if !s.Done() {
			e.recoverJob(ctx, &s)
		}
		o := &Job{e: e, snap: s, done: make(chan struct{}), cancel: func() {}}
		close(o.done)
		e.jobs[s.JobID] = o
		e.order = append(e.order, o)
		h.records[s.JobID] = s
	}
	slices.SortStableFunc(e.order, func(a, b *Job) int { return a.snap.StartedAt.Compare(b.snap.StartedAt) })
	e.prune()
	if len(snaps) > 0 {
		e.flush()
	}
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

func (s *Snapshot) unknown(now time.Time, reason string) {
	s.State = Unknown
	s.EndedAt = new(now.UTC())
	s.Error = &Error{Code: rpc.CodeUnavailable, Message: reason}
}

func (e *Engine) admit(s Snapshot) error {
	h := e.history
	if h == nil || s.Kind == "service.logs" {
		return nil
	}
	if h.records == nil {
		return rpc.NewError(rpc.CodeUnavailable, "cannot read private job history. No change started")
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
		return rpc.NewError(rpc.CodeUnavailable, "cannot save private job history. No change started")
	}
	return nil
}

func (e *Engine) flush() {
	h := e.history
	if h == nil || h.records == nil || e.ctx.Err() != nil {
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
