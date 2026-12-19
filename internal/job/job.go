// Package job runs asynchronous work and publishes progress and results on
// job.event and output on job.log. Each job has its own context and bounded log.
package job

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// The topics job events are published on: a job's log lines on LogTopic,
// its progress and its end on Topic, so following jobs' progress never means
// following every line they log.
const (
	Topic    = "job.event"
	LogTopic = "job.log"
	// Older fleet followers republish job.event in shared inventory.
	PrivateTopic    = "job.private.event"
	PrivateLogTopic = "job.private.log"
)

// State is where a job is in its life.
type State string

// A job is running until it ends in one of the other states.
const (
	Running   State = "running"
	Succeeded State = "succeeded"
	Failed    State = "failed"
	Canceled  State = "canceled"
	Unknown   State = "unknown"
)

// States are every state, running first.
var States = []State{Running, Succeeded, Failed, Canceled, Unknown}

// Stream is where a log line came from.
type Stream string

// A job's own notes are info; a program's output is stdout or stderr.
const (
	Stdout Stream = "stdout"
	Stderr Stream = "stderr"
	Info   Stream = "info"
)

// EventKind is what a job event reports.
type EventKind string

// A job sends log and progress events while it runs, then one done event.
const (
	EventLog      EventKind = "log"
	EventProgress EventKind = "progress"
	EventDone     EventKind = "done"
)

// Bounds on what the engine keeps.
const (
	// maxLogLines and maxLogBytes bound each job's log: the oldest lines are
	// dropped first.
	maxLogLines = 2000
	maxLogBytes = 512 << 10
	// maxLine bounds one log line; a longer one is cut.
	maxLine = 4 << 10
	// keepFinished and keepFor bound the finished jobs kept: at most
	// keepFinished of them, none finished longer than keepFor ago.
	keepFinished = 200
	keepFor      = 24 * time.Hour
	// logBurst and logEvery pace a job's log lines: after a burst of
	// logBurst, one every logEvery, so a chatty program is slowed by its
	// own output rather than flooding the event bus.
	logBurst = 64
	logEvery = 2 * time.Millisecond
)

// Func is a job. It should stop soon after ctx is done, which happens when
// the job is canceled or the server shuts down. What it returns becomes the
// job's result, which must marshal to JSON. A failed or canceled job can return a
// partial result alongside its error.
type Func func(ctx context.Context, o *Job) (result any, err error)

// Error is a failed job's error.
type Error struct {
	Code    rpc.ErrorCode `json:"code" doc:"A string code, as in API errors: internal, timeout, unavailable and so on."`
	Message string        `json:"message"`
	Field   string        `json:"field,omitempty" doc:"The parameter responsible for the error, when known."`
}

// Progress is a job's latest progress report.
type Progress struct {
	Message string   `json:"message,omitempty"`
	Percent *float64 `json:"percent,omitempty" doc:"From 0 to 100, when the job can tell."`
}

// LogLine is one line of a job's log.
type LogLine struct {
	LineNo int       `json:"line_no" doc:"The line's number in the job's log, from 1. The log keeps only the most recent lines, so the first one kept may be later than 1."`
	Time   time.Time `json:"time"`
	Stream Stream    `json:"stream" doc:"stdout or stderr for a program's output, info for the job's own notes."`
	Line   string    `json:"line"`
}

// Snapshot describes a job at one moment.
type Snapshot struct {
	Verification    *Verification `json:"verification,omitempty" doc:"Expected and observed identities for a reboot or managed restart."`
	HostID          string        `json:"host_id,omitempty" doc:"Stable identity of the server that accepted the job."`
	LogsUnavailable bool          `json:"logs_unavailable,omitempty" doc:"The server restarted and no longer has this log."`
	JobID           string        `json:"job_id" doc:"Names the job in job.get, job.wait, job.cancel and its events."`
	Kind            string        `json:"kind" doc:"What the job does, usually the method that started it, such as os.update."`
	State           State         `json:"state" doc:"running, then succeeded, failed, canceled or unknown."`
	StartedAt       time.Time     `json:"started_at"`
	EndedAt         *time.Time    `json:"ended_at,omitempty"`
	// CancelRequested records an explicit request to stop a running job.
	// Server shutdown alone leaves it false.
	CancelRequested bool            `json:"cancel_requested,omitempty" doc:"Whether job.cancel requested a stop. Only state=canceled confirms the job stopped due to cancellation."`
	Progress        *Progress       `json:"progress,omitempty" doc:"The job's latest progress report, if it makes any."`
	Result          json.RawMessage `json:"result,omitempty" doc:"The result for this kind of job. Failed or canceled jobs can report partial effects."`
	Error           *Error          `json:"error,omitempty" doc:"Why a failed job failed."`
	LogLines        int             `json:"log_lines,omitempty" doc:"How many lines the job has logged."`
	Logs            []LogLine       `json:"logs,omitempty" doc:"The job's most recent log lines, when asked for."`
}

// Done reports whether the job has ended.
func (s Snapshot) Done() bool { return s.State != Running }

// Event is a job event's data, published on Topic, or on LogTopic for a
// log line. Fields that don't apply to its kind are left out.
type Event struct {
	private bool
	Scope   json.RawMessage `json:"-"`
	JobID   string          `json:"job_id"`
	Kind    EventKind       `json:"kind"`
	// JobKind is the job's kind, such as os.update, so a follower can tell
	// jobs apart without asking.
	JobKind string `json:"job_kind"`
	// For a log event.
	LineNo int    `json:"line_no,omitempty"`
	Stream Stream `json:"stream,omitempty"`
	Line   string `json:"line,omitempty"`
	// For a progress event.
	Message string   `json:"message,omitempty"`
	Percent *float64 `json:"percent,omitempty"`
	// For the done event.
	Verification *Verification   `json:"verification,omitempty"`
	State        State           `json:"state,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Error        *Error          `json:"error,omitempty"`
}

// Topic is the topic ev is published on.
func (ev Event) Topic() string {
	if ev.private {
		if ev.Kind == EventLog {
			return PrivateLogTopic
		}
		return PrivateTopic
	}
	if ev.Kind == EventLog {
		return LogTopic
	}
	return Topic
}

// Engine runs jobs and remembers them. It's safe for concurrent use.
type Engine struct {
	recovery  map[string]Recovery
	access    sync.Map // job kind -> Access, registered before accepting jobs
	history   *history
	verifiers map[string]Verifier
	ctx       context.Context
	publish   func(Event)
	now       func() time.Time
	// Bounds, which tests lower.
	keepFinished int
	keepFor      time.Duration
	logEvery     time.Duration

	mu       sync.Mutex
	jobs     map[string]*Job
	order    []*Job // by start
	draining *Job   // holds admission through completion of an idle-only change
	closed   bool   // Wait has begun: no more goroutines
	workers  sync.WaitGroup
	// keys are StartExclusive's keys, each held while its job starts and
	// naming it while it runs.
	keys map[string]*key
}

// key is one of StartExclusive's keys.
type key struct {
	mu      sync.Mutex // held while a job of the key starts
	current string     // the running job's ID, or ""
}

// NewEngine returns an engine whose jobs run until ctx, the server's
// lifetime, is done, and which calls publish with each job event. publish
// must not block, and is called in each job's event order.
//
// Without Restore, jobs report the worker's outcome even during shutdown.
// Servers call Restore so interrupted changes remain unknown unless the
// replacement can verify them.
func NewEngine(ctx context.Context, publish func(Event)) *Engine {
	if publish == nil {
		publish = func(Event) {}
	}
	return &Engine{
		ctx:          ctx,
		publish:      publish,
		now:          time.Now,
		keepFinished: keepFinished,
		keepFor:      keepFor,
		logEvery:     logEvery,
		jobs:         map[string]*Job{},
		keys:         map[string]*key{},
	}
}

// Job is the handle passed to a running function.
type Job struct {
	e       *Engine
	cancel  context.CancelFunc
	stopped <-chan struct{} // the job's context's Done
	done    chan struct{}   // closed when the job ends
	// paced is when the next log line may be published; only the job's
	// goroutines log, under paceMu.
	paceMu sync.Mutex
	paced  time.Time

	mu sync.Mutex
	// snap is the job as it stands, without its logs. Its JobID and Kind never
	// change, so they may be read without mu.
	snap     Snapshot
	logs     []LogLine // logs[head:] are kept
	head     int
	logBytes int
	// uncancelable is set once the job can't safely be stopped.
	uncancelable bool
	historical   json.RawMessage
}

// ID is the job's ID.
func (o *Job) ID() string { return o.snap.JobID }

// errShuttingDown is the error for what the server's shutdown stops.
func errShuttingDown() error {
	return rpc.NewError(rpc.CodeUnavailable, "the server is shutting down")
}

// Start starts fn as a job of kind, such as "os.update", and returns its
// snapshot at once. It fails with unavailable once the server is shutting
// down.
func (e *Engine) Start(kind string, fn Func) (Snapshot, error) {
	return e.StartRecorded(kind, nil, fn)
}

// StartRecorded commits the full initial record with acceptance, before
// the worker is started. An interrupted coordinator never loses unsent rows.
func (e *Engine) StartRecorded(kind string, initial HistoricalResult, fn Func) (Snapshot, error) {
	var record json.RawMessage
	if initial != nil {
		data, err := json.Marshal(initial.HistoryResult())
		if err != nil {
			return Snapshot{}, err
		}
		record = data
	}
	e.mu.Lock()
	if e.closed || e.ctx.Err() != nil {
		e.mu.Unlock()
		return Snapshot{}, errShuttingDown()
	}
	if active := e.draining; active != nil && kind != "service.logs" {
		e.mu.Unlock()
		return Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "wait for job %s before starting another change", active.ID())
	}
	ctx, cancel := context.WithCancel(e.ctx)
	now := e.now().UTC()
	o := &Job{e: e, cancel: cancel, stopped: ctx.Done(), done: make(chan struct{}),
		historical: record, snap: Snapshot{JobID: newID(now), Kind: kind, State: Running, StartedAt: now, Result: record}}
	if e.history != nil {
		o.snap.HostID = e.history.hostID
	}
	if err := e.admit(o.snap); err != nil {
		cancel()
		e.mu.Unlock()
		return Snapshot{}, err
	}
	e.jobs[o.snap.JobID] = o
	e.order = append(e.order, o)
	e.workers.Add(1)
	e.mu.Unlock()

	snap := o.snapshot(false)
	go func() {
		defer func() {
			// An uncancelable job already stopped counting for Wait.
			o.mu.Lock()
			uncancelable := o.uncancelable
			o.mu.Unlock()
			if !uncancelable {
				e.workers.Done()
			}
		}()
		raw, internal, err := run(ctx, o, fn)
		o.finish(raw, err, ctx.Err() != nil && !internal)
	}()
	return snap, nil
}

// StartExclusive starts fn as a job of kind, as Start does, unless another
// job started with the same key is running: then it fails with unavailable,
// naming that job. Only one job of a key runs at a time, such as one upgrade
// of the same tools. check, if set, runs first, while the key is held, so a
// call that can't start fails at once; its error is returned as is. A call
// while another of the key starts waits for it, so it learns its job_id.
func (e *Engine) StartExclusive(kind, keyName string, check func() error, fn Func) (Snapshot, error) {
	e.mu.Lock()
	k := e.keys[keyName]
	if k == nil {
		k = &key{}
		e.keys[keyName] = k
	}
	e.mu.Unlock()

	k.mu.Lock()
	defer k.mu.Unlock()
	if k.current != "" {
		return Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "%s can't start while job %s runs; job.wait for it first", kind, k.current)
	}
	if check != nil {
		if err := check(); err != nil {
			return Snapshot{}, err
		}
	}
	snap, err := e.Start(kind, func(ctx context.Context, o *Job) (any, error) {
		defer func() {
			k.mu.Lock()
			if k.current == o.ID() {
				k.current = ""
			}
			k.mu.Unlock()
		}()
		return fn(ctx, o)
	})
	if err != nil {
		return Snapshot{}, err
	}
	k.current = snap.JobID
	return snap, nil
}

// WaitForIdle waits for other changes and then holds admission until this
// job finishes. Check and reserve under the same lock as StartRecorded.
// Allow existing coordinators to start their child jobs while we wait.
func (o *Job) WaitForIdle(ctx context.Context) error {
	e := o.e
	for {
		e.mu.Lock()
		var other *Job
		for _, j := range e.order {
			if j != o && j.snap.Kind != "service.logs" && !j.isDone() {
				other = j
				break
			}
		}
		if other == nil {
			e.draining = o
			e.mu.Unlock()
			return nil
		}
		e.mu.Unlock()
		if e.Private(other.snap.Kind) {
			o.Logf("Waiting for another job to finish.")
		} else {
			o.Logf("Waiting for job %s to finish.", other.ID())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-other.done:
		}
	}
}

// SetUncancelable marks the job as one that can't safely be stopped, such as
// one that has started changing the system: from now on job.cancel
// refuses it, and shutdown doesn't wait for it. Only the job may call it.
func (o *Job) SetUncancelable() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.setUncancelable()
}

// TrySetUncancelable marks the job uncancelable, as SetUncancelable does,
// unless it has already been asked to stop, by job.cancel or the server's
// shutdown: then it leaves the job as it is, reports false, and the job
// should return without changing anything. Only the job may call it.
func (o *Job) TrySetUncancelable() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	select {
	case <-o.stopped:
		return false
	default:
	}
	if o.snap.CancelRequested {
		return false
	}
	o.setUncancelable()
	return true
}

// setUncancelable marks the job uncancelable. o.mu must be held.
func (o *Job) setUncancelable() {
	if o.uncancelable || o.snap.State != Running {
		return
	}
	o.uncancelable = true
	o.e.workers.Done()
}

// run runs the job and returns its result as JSON, or its error. internal
// reports an error that isn't the job's own, a panic or a result that won't
// marshal, which fails the job even if it was canceled.
func run(ctx context.Context, o *Job, fn Func) (raw json.RawMessage, internal bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			raw, internal, err = nil, true, rpc.Errorf(rpc.CodeInternal, "%s panicked: %v", o.snap.Kind, p)
		}
	}()
	result, err := fn(ctx, o)
	if result == nil {
		return nil, false, err
	}
	if h, ok := result.(HistoricalResult); ok {
		o.historical, _ = json.Marshal(h.HistoryResult())
	}
	raw, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		return nil, true, rpc.Errorf(rpc.CodeInternal, "encoding %s's result: %v", o.snap.Kind, marshalErr)
	}
	return raw, false, err
}

// finish ends the job, as canceled if it failed with canceled set.
func (o *Job) finish(raw json.RawMessage, err error, canceled bool) {
	e := o.e
	e.mu.Lock()
	defer e.mu.Unlock()
	o.mu.Lock()
	// Decide once under e.mu. If shutdown wins, the worker's return cannot
	// prove what happened. An uncancelable worker can even outlive our
	// history lock. Only the replacement can resolve pending verification.
	h := e.history
	persisted := h != nil && o.snap.Kind != "service.logs"
	interrupted := persisted && (e.ctx.Err() != nil || h.lock == nil)
	if interrupted && o.snap.Verification != nil {
		o.mu.Unlock()
		o.cancel()
		return
	}
	if raw == nil && o.snap.Result != nil {
		raw = o.snap.Result
	}
	ended := o.e.now().UTC()
	o.snap.EndedAt = &ended
	switch {
	case interrupted:
		o.snap.unknown(ended, interruptedReason)
		o.snap.Result = raw
	case err == ErrUnverified:
		reason := ErrUnverified.Error()
		if o.snap.Verification != nil {
			reason = "replacement has not been verified"
		}
		o.snap.unknown(ended, reason)
		o.snap.Result = raw
	case err == nil:
		o.snap.State, o.snap.Result = Succeeded, raw
	case canceled:
		o.snap.State, o.snap.Result = Canceled, raw
	default:
		e := rpc.AsError(err)
		o.snap.State, o.snap.Result, o.snap.Error = Failed, raw, &Error{Code: e.Data.Code, Message: e.Message, Field: e.Data.Field}
	}
	if persisted && h.lock != nil {
		stored := o.snap
		stored.LogLines, stored.Progress, stored.Result = 0, nil, o.historical
		if stored.Error != nil && stored.State != Unknown {
			stored.Error = &Error{Code: stored.Error.Code, Field: stored.Error.Field, Message: "job failed. Diagnostic output was not retained"}
		}
		h.records[stored.JobID] = stored
	}
	o.mu.Unlock()
	e.prune(persisted)
	o.mu.Lock()
	o.publish(Event{Kind: EventDone, Verification: o.snap.Verification, State: o.snap.State, Result: o.snap.Result, Error: o.snap.Error})
	close(o.done)
	if e.draining == o {
		e.draining = nil
	}
	o.mu.Unlock()
	o.cancel()
}

// publish runs under the job lock. Choose the private topic before
// dispatch, even for a subscriber authorized to inspect this job.
func (o *Job) publish(ev Event) {
	ev.JobID, ev.JobKind = o.snap.JobID, o.snap.Kind
	ev.private = o.e.Private(ev.JobKind)
	if ev.private {
		ev.Scope = o.snap.Result
	}
	o.e.publish(ev)
}

// Log adds a line to the job's log and publishes it. Lines logged after the
// job ends are dropped. Past a burst, it waits briefly before each line, so
// a program writing faster than the log is published is slowed down, until
// the job is asked to stop.
func (o *Job) Log(stream Stream, line string) {
	o.pace()
	if len(line) > maxLine {
		line = strings.ToValidUTF8(line[:maxLine], "") + "…"
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.snap.State != Running {
		return
	}
	o.snap.LogLines++
	l := LogLine{LineNo: o.snap.LogLines, Time: o.e.now().UTC(), Stream: stream, Line: line}
	o.logs = append(o.logs, l)
	o.logBytes += len(line)
	for len(o.logs)-o.head > maxLogLines || o.logBytes > maxLogBytes {
		o.logBytes -= len(o.logs[o.head].Line)
		o.logs[o.head] = LogLine{}
		o.head++
	}
	if o.head > len(o.logs)/2 {
		n := copy(o.logs, o.logs[o.head:])
		clear(o.logs[n:])
		o.logs, o.head = o.logs[:n], 0
	}
	o.publish(Event{Kind: EventLog, LineNo: l.LineNo, Stream: stream, Line: line})
}

// pace waits until the next log line may be published: at once for the
// first logBurst lines, then one every logEvery.
func (o *Job) pace() {
	every := o.e.logEvery
	if every <= 0 {
		return
	}
	o.paceMu.Lock()
	now := time.Now()
	if earliest := now.Add(-logBurst * every); o.paced.Before(earliest) {
		o.paced = earliest
	}
	o.paced = o.paced.Add(every)
	wait := o.paced.Sub(now)
	o.paceMu.Unlock()
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-o.stopped:
	}
}

// Logf logs a formatted info line.
func (o *Job) Logf(format string, args ...any) {
	o.Log(Info, fmt.Sprintf(format, args...))
}

// Writer returns a writer that logs what's written to it on stream a line
// at a time, so a program's output, or anything else that writes to an
// io.Writer, can log into the job. Close logs a last line that didn't end in
// a newline. A line longer than the log keeps is cut. The writer isn't safe
// for concurrent writes.
func (o *Job) Writer(stream Stream) io.WriteCloser {
	return &lineWriter{o: o, stream: stream}
}

// Progress reports the job's progress: a message, and how far along it is
// from 0 to 100 if it can tell, or nil.
func (o *Job) Progress(message string, percent *float64) {
	if percent != nil {
		if math.IsNaN(*percent) {
			percent = nil
		} else {
			p := min(max(*percent, 0), 100)
			percent = &p
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.snap.State != Running {
		return
	}
	o.snap.Progress = &Progress{Message: message, Percent: percent}
	o.publish(Event{Kind: EventProgress, Message: message, Percent: percent})
}

// snapshot copies the job, with its kept log lines if withLogs. What its
// pointers point at is never changed, only replaced, so sharing them is safe.
func (o *Job) snapshot(withLogs bool) Snapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.snap
	if withLogs {
		s.Logs = slices.Clone(o.logs[o.head:])
	}
	return s
}

// ValidateID rejects a missing value before a client connects or a server reads history.
func ValidateID(id string) error {
	if id == "" {
		return rpc.NewError(rpc.CodeBadRequest, "job_id cannot be empty").WithField("job_id")
	}
	return nil
}

// find returns the job with id, after forgetting the finished jobs past the
// bounds, so every method agrees on which jobs are kept.
func (e *Engine) find(id string) (*Job, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prune(false)
	o, ok := e.jobs[id]
	if !ok && e.history != nil && e.history.records == nil {
		return nil, UnavailableHistory()
	}
	if !ok {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no job %q here; finished jobs are kept for %s, at most %d of them", id, e.keepFor, e.keepFinished).WithField("job_id")
	}
	return o, nil
}

// Get describes job id, with its kept log lines if withLogs. Its error is
// not_found for an unknown job.
func (e *Engine) Get(id string, withLogs bool) (Snapshot, error) {
	o, err := e.find(id)
	if err != nil {
		return Snapshot{}, err
	}
	return o.snapshot(withLogs), nil
}

// List describes the jobs in state, or every job if state is empty, newest
// first, without their logs. A nil slice means history is unavailable.
func (e *Engine) List(state State) []Snapshot {
	e.mu.Lock()
	if e.history != nil && e.history.records == nil {
		e.mu.Unlock()
		return nil
	}
	e.prune(false)
	jobs := slices.Clone(e.order)
	e.mu.Unlock()
	list := []Snapshot{}
	for _, o := range slices.Backward(jobs) {
		if s := o.snapshot(false); state == "" || s.State == state {
			list = append(list, s)
		}
	}
	return list
}

// Await waits up to timeout for job id to end and returns its snapshot,
// which is still running if it didn't end in time. It returns early with
// ctx's error if ctx is done, and fails with unavailable if the server shuts
// down first.
func (e *Engine) Await(ctx context.Context, id string, timeout time.Duration) (Snapshot, error) {
	o, err := e.find(id)
	if err != nil {
		return Snapshot{}, err
	}
	if !o.isDone() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-o.done:
		case <-timer.C:
		case <-e.ctx.Done():
			return Snapshot{}, errShuttingDown()
		case <-ctx.Done():
			if e.ctx.Err() != nil {
				return Snapshot{}, errShuttingDown()
			}
			return Snapshot{}, ctx.Err()
		}
	}
	return o.snapshot(false), nil
}

// Cancel asks job id to stop, then waits up to grace for it to, and returns
// its snapshot. Canceling a job that has ended does nothing; canceling one
// marked uncancelable fails with refused.
func (e *Engine) Cancel(ctx context.Context, id string, grace time.Duration) (Snapshot, error) {
	o, err := e.find(id)
	if err != nil {
		return Snapshot{}, err
	}
	o.mu.Lock()
	if o.snap.State == Running {
		if o.uncancelable {
			o.mu.Unlock()
			return Snapshot{}, rpc.Errorf(rpc.CodeRefused, "job %s can't be canceled: its %s has started changing the system, and stopping it midway could leave the system broken; job.wait for it to end", id, o.snap.Kind)
		}
		o.snap.CancelRequested = true
	}
	o.mu.Unlock()
	o.cancel()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-o.done:
	case <-timer.C:
	case <-ctx.Done():
	}
	return o.snapshot(false), nil
}

// Wait waits for every job to return, except those marked uncancelable.
// Jobs can't start afterwards. Cancel the engine's context first, or Wait
// waits for the jobs to finish on their own.
func (e *Engine) Wait() {
	e.mu.Lock()
	e.closed = true
	if h := e.history; h != nil && h.expiry != nil {
		h.expiry.Stop()
	}
	e.mu.Unlock()
	e.workers.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	if h := e.history; h != nil && h.lock != nil {
		h.lock.Close()
		h.lock = nil
	}
}

// prune forgets the finished jobs past the bounds: those that ended more
// than keepFor ago, then the earliest to end beyond keepFinished. It never
// forgets a running job. e.mu must be held.
func (e *Engine) prune(dirty bool) {
	cutoff := e.now().Add(-e.keepFor)
	type finished struct {
		id    string
		ended time.Time
	}
	var changes, streams []finished
	var earliest time.Time
	forget := func(id string) {
		delete(e.jobs, id)
		if h := e.history; h != nil {
			if _, ok := h.records[id]; ok {
				delete(h.records, id)
				dirty = true
			}
		}
	}
	for id, o := range e.jobs {
		o.mu.Lock()
		ended := o.snap.EndedAt
		o.mu.Unlock()
		switch {
		case ended == nil:
		case !ended.After(cutoff):
			forget(id)
		case o.snap.Kind == "service.logs":
			streams = append(streams, finished{id, *ended})
		default:
			changes = append(changes, finished{id, *ended})
		}
	}
	for _, kept := range [][]finished{changes, streams} {
		if excess := len(kept) - e.keepFinished; excess > 0 {
			slices.SortFunc(kept, func(a, b finished) int { return a.ended.Compare(b.ended) })
			for _, f := range kept[:excess] {
				forget(f.id)
			}
			kept = kept[excess:]
		}
		for _, f := range kept {
			if earliest.IsZero() || f.ended.Before(earliest) {
				earliest = f.ended
			}
		}
	}
	if dirty {
		e.flush()
	}
	if h := e.history; h != nil && !e.closed && !earliest.IsZero() {
		delay := earliest.Add(e.keepFor).Sub(e.now())
		if h.expiry == nil {
			h.expiry = time.AfterFunc(delay, func() { e.mu.Lock(); defer e.mu.Unlock(); e.prune(false) })
		} else {
			h.expiry.Reset(delay)
		}
	}
	if len(e.order) != len(e.jobs) {
		e.order = slices.DeleteFunc(e.order, func(o *Job) bool { return e.jobs[o.snap.JobID] == nil })
	}
}

func (o *Job) isDone() bool {
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

// crockford is Crockford's base 32 alphabet, as ULIDs use.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newID returns a job ID: job_ and a ULID, 26 characters of a 48-bit
// millisecond timestamp and 80 random bits, so IDs sort by start time.
func newID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	rand.Read(b[6:])
	// 26 characters hold 130 bits: the 128 bits with two leading zeros.
	var out [26]byte
	for i := range out {
		v := 0
		for j := range 5 {
			v <<= 1
			if bit := i*5 + j - 2; bit >= 0 && b[bit/8]>>(7-bit%8)&1 == 1 {
				v |= 1
			}
		}
		out[i] = crockford[v]
	}
	return "job_" + string(out[:])
}
