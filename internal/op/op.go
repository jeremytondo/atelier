// Package op runs Atelier's long-running jobs as ops: asynchronous
// operations that a method starts and returns at once, whose progress and
// log lines stream as op.event events, and whose end anyone can wait for.
//
// A method that starts a job calls Engine.Start and returns its Snapshot,
// {"op_id": "op_01J...", "state": "running", ...}. The job runs in its own
// goroutine, bound to the server's lifetime and its own cancel, logs through
// its *Op, and ends in one of the terminal states. The Engine keeps a bounded
// log of each op, and a bounded history of finished ones, so its memory stays
// capped however many ops run.
package op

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

// The topics op events are published on: an op's log lines on LogTopic,
// its progress and its end on Topic, so following ops' progress never means
// following every line they log.
const (
	Topic    = "op.event"
	LogTopic = "op.log"
)

// State is where an op is in its life.
type State string

// An op is running until it ends in one of the other states.
const (
	Running   State = "running"
	Succeeded State = "succeeded"
	Failed    State = "failed"
	Canceled  State = "canceled"
)

// States are every state, running first.
var States = []State{Running, Succeeded, Failed, Canceled}

// Stream is where a log line came from.
type Stream string

// A job's own notes are info; a program's output is stdout or stderr.
const (
	Stdout Stream = "stdout"
	Stderr Stream = "stderr"
	Info   Stream = "info"
)

// EventKind is what an op event reports.
type EventKind string

// An op sends log and progress events while it runs, then one done event.
const (
	EventLog      EventKind = "log"
	EventProgress EventKind = "progress"
	EventDone     EventKind = "done"
)

// Bounds on what the engine keeps.
const (
	// maxLogLines and maxLogBytes bound each op's log: the oldest lines are
	// dropped first.
	maxLogLines = 2000
	maxLogBytes = 512 << 10
	// maxLine bounds one log line; a longer one is cut.
	maxLine = 4 << 10
	// keepFinished and keepFor bound the finished ops kept: at most
	// keepFinished of them, none finished longer than keepFor ago.
	keepFinished = 200
	keepFor      = 24 * time.Hour
	// logBurst and logEvery pace an op's log lines: after a burst of
	// logBurst, one every logEvery, so a chatty program is slowed by its
	// own output rather than flooding the event bus.
	logBurst = 64
	logEvery = 2 * time.Millisecond
)

// Func is a job. It should stop soon after ctx is done, which happens when
// the op is canceled or the server shuts down. What it returns becomes the
// op's result, which must marshal to JSON. A failed or canceled job can return a
// partial result alongside its error.
type Func func(ctx context.Context, o *Op) (result any, err error)

// Error is a failed op's error.
type Error struct {
	Code    rpc.ErrorCode `json:"code" doc:"A string code, as in API errors: internal, timeout, unavailable and so on."`
	Message string        `json:"message"`
	Field   string        `json:"field,omitempty" doc:"The parameter responsible for the error, when known."`
}

// Progress is an op's latest progress report.
type Progress struct {
	Message string   `json:"message,omitempty"`
	Percent *float64 `json:"percent,omitempty" doc:"From 0 to 100, when the job can tell."`
}

// LogLine is one line of an op's log.
type LogLine struct {
	LineNo int       `json:"line_no" doc:"The line's number in the op's log, from 1. The log keeps only the most recent lines, so the first one kept may be later than 1."`
	Time   time.Time `json:"time"`
	Stream Stream    `json:"stream" doc:"stdout or stderr for a program's output, info for the job's own notes."`
	Line   string    `json:"line"`
}

// Snapshot describes an op at one moment.
type Snapshot struct {
	OpID      string     `json:"op_id" doc:"Names the op in op.get, op.wait, op.cancel and its events."`
	Kind      string     `json:"kind" doc:"What the op does, usually the method that started it, such as os.update."`
	State     State      `json:"state" doc:"running, then succeeded, failed or canceled."`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// CancelRequested is set once op.cancel, or shutdown, asks the job to
	// stop; a job that finishes anyway still succeeds.
	CancelRequested bool            `json:"cancel_requested,omitempty" doc:"Whether the op has been asked to stop. It's canceled once the job stops, unless it finished first."`
	Progress        *Progress       `json:"progress,omitempty" doc:"The job's latest progress report, if it makes any."`
	Result          json.RawMessage `json:"result,omitempty" doc:"The result for this kind of op. Failed or canceled ops can report partial effects."`
	Error           *Error          `json:"error,omitempty" doc:"Why a failed op failed."`
	LogLines        int             `json:"log_lines,omitempty" doc:"How many lines the op has logged."`
	Logs            []LogLine       `json:"logs,omitempty" doc:"The op's most recent log lines, when asked for."`
}

// Done reports whether the op has ended.
func (s Snapshot) Done() bool { return s.State != Running }

// Event is an op event's data, published on Topic, or on LogTopic for a
// log line. Fields that don't apply to its kind are left out.
type Event struct {
	OpID string    `json:"op_id"`
	Kind EventKind `json:"kind"`
	// OpKind is the op's kind, such as os.update, so a follower can tell
	// ops apart without asking.
	OpKind string `json:"op_kind"`
	// For a log event.
	LineNo int    `json:"line_no,omitempty"`
	Stream Stream `json:"stream,omitempty"`
	Line   string `json:"line,omitempty"`
	// For a progress event.
	Message string   `json:"message,omitempty"`
	Percent *float64 `json:"percent,omitempty"`
	// For the done event.
	State  State           `json:"state,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Topic is the topic ev is published on.
func (ev Event) Topic() string {
	if ev.Kind == EventLog {
		return LogTopic
	}
	return Topic
}

// Engine runs ops and remembers them. It's safe for concurrent use.
type Engine struct {
	ctx     context.Context
	publish func(Event)
	now     func() time.Time
	// Bounds, which tests lower.
	keepFinished int
	keepFor      time.Duration
	logEvery     time.Duration

	mu     sync.Mutex
	ops    map[string]*Op
	order  []*Op // by start
	closed bool  // Wait has begun: no more goroutines
	jobs   sync.WaitGroup
	// keys are StartExclusive's keys, each held while its op starts and
	// naming it while it runs.
	keys map[string]*key
}

// key is one of StartExclusive's keys.
type key struct {
	mu      sync.Mutex // held while an op of the key starts
	current string     // the running op's ID, or ""
}

// NewEngine returns an engine whose ops run until ctx, the server's
// lifetime, is done, and which calls publish with each op event. publish
// must not block, and is called in each op's event order.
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
		ops:          map[string]*Op{},
		keys:         map[string]*key{},
	}
}

// Op is a running job's handle on its op.
type Op struct {
	e       *Engine
	cancel  context.CancelFunc
	stopped <-chan struct{} // the op's context's Done
	done    chan struct{}   // closed when the op ends
	// paced is when the next log line may be published; only the job's
	// goroutines log, under paceMu.
	paceMu sync.Mutex
	paced  time.Time

	mu sync.Mutex
	// snap is the op as it stands, without its logs. Its OpID and Kind never
	// change, so they may be read without mu.
	snap     Snapshot
	logs     []LogLine // logs[head:] are kept
	head     int
	logBytes int
	// uncancelable is set once the job can't safely be stopped.
	uncancelable bool
}

// ID is the op's ID.
func (o *Op) ID() string { return o.snap.OpID }

// errShuttingDown is the error for what the server's shutdown stops.
func errShuttingDown() error {
	return rpc.NewError(rpc.CodeUnavailable, "the server is shutting down")
}

// Start starts fn as an op of kind, such as "os.update", and returns its
// snapshot at once. It fails with unavailable once the server is shutting
// down.
func (e *Engine) Start(kind string, fn Func) (Snapshot, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return Snapshot{}, errShuttingDown()
	}
	ctx, cancel := context.WithCancel(e.ctx)
	now := e.now().UTC()
	o := &Op{e: e, cancel: cancel, stopped: ctx.Done(), done: make(chan struct{}),
		snap: Snapshot{OpID: newID(now), Kind: kind, State: Running, StartedAt: now}}
	e.ops[o.snap.OpID] = o
	e.order = append(e.order, o)
	e.jobs.Add(1)
	e.mu.Unlock()

	snap := o.snapshot(false)
	go func() {
		defer func() {
			// An uncancelable job already stopped counting for Wait.
			o.mu.Lock()
			uncancelable := o.uncancelable
			o.mu.Unlock()
			if !uncancelable {
				e.jobs.Done()
			}
		}()
		raw, internal, err := run(ctx, o, fn)
		o.finish(raw, err, ctx.Err() != nil && !internal)
		e.mu.Lock()
		e.prune()
		e.mu.Unlock()
	}()
	return snap, nil
}

// StartExclusive starts fn as an op of kind, as Start does, unless another
// op started with the same key is running: then it fails with unavailable,
// naming that op. Only one op of a key runs at a time, such as one upgrade
// of the same tools. check, if set, runs first, while the key is held, so a
// call that can't start fails at once; its error is returned as is. A call
// while another of the key starts waits for it, so it learns its op_id.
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
		return Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "%s can't start while op %s runs; op.wait for it first", kind, k.current)
	}
	if check != nil {
		if err := check(); err != nil {
			return Snapshot{}, err
		}
	}
	snap, err := e.Start(kind, func(ctx context.Context, o *Op) (any, error) {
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
	k.current = snap.OpID
	return snap, nil
}

// SetUncancelable marks the op as one that can't safely be stopped, such as
// one whose job has started changing the system: from now on op.cancel
// refuses it, and shutdown doesn't wait for it. Only the job may call it.
func (o *Op) SetUncancelable() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.setUncancelable()
}

// TrySetUncancelable marks the op uncancelable, as SetUncancelable does,
// unless it has already been asked to stop, by op.cancel or the server's
// shutdown: then it leaves the op as it is, reports false, and the job
// should return without changing anything. Only the job may call it.
func (o *Op) TrySetUncancelable() bool {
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

// setUncancelable marks the op uncancelable. o.mu must be held.
func (o *Op) setUncancelable() {
	if o.uncancelable || o.snap.State != Running {
		return
	}
	o.uncancelable = true
	o.e.jobs.Done()
}

// run runs the job and returns its result as JSON, or its error. internal
// reports an error that isn't the job's own, a panic or a result that won't
// marshal, which fails the op even if it was canceled.
func run(ctx context.Context, o *Op, fn Func) (raw json.RawMessage, internal bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			raw, internal, err = nil, true, rpc.Errorf(rpc.CodeInternal, "%s panicked: %v", o.snap.Kind, p)
		}
	}()
	result, err := fn(ctx, o)
	if result == nil {
		return nil, false, err
	}
	raw, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		return nil, true, rpc.Errorf(rpc.CodeInternal, "encoding %s's result: %v", o.snap.Kind, marshalErr)
	}
	return raw, false, err
}

// finish ends the op, as canceled if it failed with canceled set.
func (o *Op) finish(raw json.RawMessage, err error, canceled bool) {
	o.mu.Lock()
	ended := o.e.now().UTC()
	o.snap.EndedAt = &ended
	switch {
	case err == nil:
		o.snap.State, o.snap.Result = Succeeded, raw
	case canceled:
		o.snap.State, o.snap.Result = Canceled, raw
	default:
		e := rpc.AsError(err)
		o.snap.State, o.snap.Result, o.snap.Error = Failed, raw, &Error{Code: e.Data.Code, Message: e.Message, Field: e.Data.Field}
	}
	o.e.publish(Event{OpID: o.snap.OpID, OpKind: o.snap.Kind, Kind: EventDone, State: o.snap.State, Result: o.snap.Result, Error: o.snap.Error})
	close(o.done)
	o.mu.Unlock()
	o.cancel()
}

// Log adds a line to the op's log and publishes it. Lines logged after the
// op ends are dropped. Past a burst, it waits briefly before each line, so
// a program writing faster than the log is published is slowed down, until
// the op is asked to stop.
func (o *Op) Log(stream Stream, line string) {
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
	o.e.publish(Event{OpID: o.snap.OpID, OpKind: o.snap.Kind, Kind: EventLog, LineNo: l.LineNo, Stream: stream, Line: line})
}

// pace waits until the next log line may be published: at once for the
// first logBurst lines, then one every logEvery.
func (o *Op) pace() {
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
func (o *Op) Logf(format string, args ...any) {
	o.Log(Info, fmt.Sprintf(format, args...))
}

// Writer returns a writer that logs what's written to it on stream a line
// at a time, so a program's output, or anything else that writes to an
// io.Writer, can log into the op. Close logs a last line that didn't end in
// a newline. A line longer than the log keeps is cut. The writer isn't safe
// for concurrent writes.
func (o *Op) Writer(stream Stream) io.WriteCloser {
	return &lineWriter{o: o, stream: stream}
}

// Progress reports the job's progress: a message, and how far along it is
// from 0 to 100 if it can tell, or nil.
func (o *Op) Progress(message string, percent *float64) {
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
	o.e.publish(Event{OpID: o.snap.OpID, OpKind: o.snap.Kind, Kind: EventProgress, Message: message, Percent: percent})
}

// snapshot copies the op, with its kept log lines if withLogs. What its
// pointers point at is never changed, only replaced, so sharing them is safe.
func (o *Op) snapshot(withLogs bool) Snapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.snap
	if withLogs {
		s.Logs = slices.Clone(o.logs[o.head:])
	}
	return s
}

// find returns the op with id, after forgetting the finished ops past the
// bounds, so every method agrees on which ops are kept.
func (e *Engine) find(id string) (*Op, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prune()
	o, ok := e.ops[id]
	if !ok {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no op %q here; finished ops are kept for %s, at most %d of them", id, e.keepFor, e.keepFinished).WithField("op_id")
	}
	return o, nil
}

// Get describes op id, with its kept log lines if withLogs. Its error is
// not_found for an unknown op.
func (e *Engine) Get(id string, withLogs bool) (Snapshot, error) {
	o, err := e.find(id)
	if err != nil {
		return Snapshot{}, err
	}
	return o.snapshot(withLogs), nil
}

// List describes the ops in state, or every op if state is empty, newest
// first, without their logs.
func (e *Engine) List(state State) []Snapshot {
	e.mu.Lock()
	e.prune()
	ops := slices.Clone(e.order)
	e.mu.Unlock()
	list := []Snapshot{}
	for _, o := range slices.Backward(ops) {
		if s := o.snapshot(false); state == "" || s.State == state {
			list = append(list, s)
		}
	}
	return list
}

// Await waits up to timeout for op id to end and returns its snapshot,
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

// Cancel asks op id to stop, then waits up to grace for it to, and returns
// its snapshot. Canceling an op that has ended does nothing; canceling one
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
			return Snapshot{}, rpc.Errorf(rpc.CodeRefused, "op %s can't be canceled: its %s has started changing the system, and stopping it midway could leave the system broken; op.wait for it to end", id, o.snap.Kind)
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
// Ops can't start afterwards. Cancel the engine's context first, or Wait
// waits for the jobs to finish on their own.
func (e *Engine) Wait() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.jobs.Wait()
}

// prune forgets the finished ops past the bounds: those that ended more
// than keepFor ago, then the earliest to end beyond keepFinished. It never
// forgets a running op. e.mu must be held.
func (e *Engine) prune() {
	cutoff := e.now().Add(-e.keepFor)
	type finished struct {
		id    string
		ended time.Time
	}
	var kept []finished
	for id, o := range e.ops {
		o.mu.Lock()
		ended := o.snap.EndedAt
		o.mu.Unlock()
		switch {
		case ended == nil:
		case ended.Before(cutoff):
			delete(e.ops, id)
		default:
			kept = append(kept, finished{id, *ended})
		}
	}
	if excess := len(kept) - e.keepFinished; excess > 0 {
		slices.SortFunc(kept, func(a, b finished) int { return a.ended.Compare(b.ended) })
		for _, f := range kept[:excess] {
			delete(e.ops, f.id)
		}
	}
	if len(e.order) != len(e.ops) {
		e.order = slices.DeleteFunc(e.order, func(o *Op) bool { return e.ops[o.snap.OpID] == nil })
	}
}

func (o *Op) isDone() bool {
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

// crockford is Crockford's base 32 alphabet, as ULIDs use.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newID returns an op ID: op_ and a ULID, 26 characters of a 48-bit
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
	return "op_" + string(out[:])
}
