package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// recorder records published events.
type recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *recorder) publish(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) of(id string) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var evs []Event
	for _, ev := range r.events {
		if ev.JobID == id {
			evs = append(evs, ev)
		}
	}
	return evs
}

func newTestEngine(t *testing.T) (*Engine, *recorder) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rec := &recorder{}
	e := NewEngine(ctx, rec.publish)
	e.logEvery = 0 // TestLogPacing paces
	t.Cleanup(func() {
		cancel()
		e.Wait()
	})
	return e, rec
}

// start starts fn as a job of kind on e.
func start(t *testing.T, e *Engine, kind string, fn Func) Snapshot {
	t.Helper()
	s, err := e.Start(kind, fn)
	if err != nil {
		t.Fatalf("starting %s: %v", kind, err)
	}
	return s
}

// await waits for job id to end.
func await(t *testing.T, e *Engine, id string) Snapshot {
	t.Helper()
	s, err := e.Await(context.Background(), id, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Done() {
		t.Fatalf("job %s didn't end: %+v", id, s)
	}
	return s
}

// ended waits for job id to end by watching it, for an engine whose context
// is done: Await fails as shutting down for a job that hasn't ended yet,
// though it may be about to.
func ended(t *testing.T, e *Engine, id string) Snapshot {
	t.Helper()
	var s Snapshot
	testutil.WaitFor(t, 10*time.Second, func() bool {
		var err error
		if s, err = e.Get(id, false); err != nil {
			t.Fatal(err)
		}
		return s.Done()
	})
	return s
}

var idPattern = regexp.MustCompile(`^job_[0-9A-HJKMNP-TV-Z]{26}$`)

func TestIDs(t *testing.T) {
	base := time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)
	var ids []string
	for i := range 50 {
		id := newID(base.Add(time.Duration(i) * time.Millisecond))
		if !idPattern.MatchString(id) {
			t.Fatalf("ID %q isn't job_ and a ULID", id)
		}
		ids = append(ids, id)
	}
	if !slices.IsSorted(ids) {
		t.Errorf("IDs don't sort by time: %v", ids)
	}
	if newID(base) == newID(base) {
		t.Error("two IDs in the same millisecond are equal")
	}
	// The timestamp is the first 10 characters, as in a ULID.
	if got := newID(time.UnixMilli(0))[4:14]; got != "0000000000" {
		t.Errorf("epoch timestamp = %q", got)
	}
}

func TestJobLifecycle(t *testing.T) {
	e, rec := newTestEngine(t)
	release := make(chan struct{})
	var handle *Job
	snap := start(t, e, "test.steps", func(ctx context.Context, o *Job) (any, error) {
		handle = o
		o.Log(Stdout, "one")
		o.Progress("halfway", new(50.0))
		o.Log(Stderr, "")
		<-release
		o.Logf("done after %d", 2)
		return map[string]int{"steps": 2}, nil
	})
	if !idPattern.MatchString(snap.JobID) || snap.Kind != "test.steps" || snap.State != Running || snap.StartedAt.IsZero() || snap.EndedAt != nil {
		t.Errorf("Start = %+v", snap)
	}
	if s, _ := e.Await(context.Background(), snap.JobID, 20*time.Millisecond); s.Done() {
		t.Fatalf("Await before the job ended = %+v", s)
	}
	close(release)
	s := await(t, e, snap.JobID)
	if s.State != Succeeded || string(s.Result) != `{"steps":2}` || s.Error != nil || s.LogLines != 3 || s.EndedAt == nil || s.Progress == nil || *s.Progress.Percent != 50 {
		t.Errorf("finished job = %+v", s)
	}

	got := rec.of(snap.JobID)
	want := []Event{
		{JobID: snap.JobID, JobKind: "test.steps", Kind: EventLog, LineNo: 1, Stream: Stdout, Line: "one"},
		{JobID: snap.JobID, JobKind: "test.steps", Kind: EventProgress, Message: "halfway", Percent: new(50.0)},
		{JobID: snap.JobID, JobKind: "test.steps", Kind: EventLog, LineNo: 2, Stream: Stderr},
		{JobID: snap.JobID, JobKind: "test.steps", Kind: EventLog, LineNo: 3, Stream: Info, Line: "done after 2"},
		{JobID: snap.JobID, JobKind: "test.steps", Kind: EventDone, State: Succeeded, Result: json.RawMessage(`{"steps":2}`)},
	}
	if a, b := marshal(t, got), marshal(t, want); a != b {
		t.Errorf("events:\n got %s\nwant %s", a, b)
	}
	// Omitted fields stay out of the wire form.
	if data := marshal(t, got[0]); data != `{"job_id":"`+snap.JobID+`","kind":"log","job_kind":"test.steps","line_no":1,"stream":"stdout","line":"one"}` {
		t.Errorf("log event = %s", data)
	}

	g, err := e.Get(snap.JobID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Logs) != 3 || g.Logs[0].Line != "one" || g.Logs[2].LineNo != 3 {
		t.Errorf("logs = %+v", g.Logs)
	}
	if g, _ := e.Get(snap.JobID, false); g.Logs != nil {
		t.Errorf("logs without asking: %+v", g.Logs)
	}
	// Nothing is logged after the job ends.
	handle.Log(Stdout, "late")
	handle.Progress("late", nil)
	if g, _ := e.Get(snap.JobID, true); g.LogLines != 3 || len(rec.of(snap.JobID)) != len(want) || g.Progress.Message != "halfway" {
		t.Errorf("logged after the job ended: %+v", g)
	}
	_, err = e.Get("job_nope", false)
	if code(err) != rpc.CodeNotFound {
		t.Errorf("Get(unknown) = %v", err)
	}
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func code(err error) rpc.ErrorCode {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.Data.Code
	}
	return ""
}

func TestFailedJobWithPartialResult(t *testing.T) {
	e, rec := newTestEngine(t)
	started := start(t, e, "test.partial", func(context.Context, *Job) (any, error) {
		return []string{"installed"}, rpc.NewError(rpc.CodeUnavailable, "second tool failed")
	})
	s := await(t, e, started.JobID)
	events := rec.of(s.JobID)
	done := events[len(events)-1]
	if s.State != Failed || s.Error == nil || string(s.Result) != `["installed"]` ||
		done.State != Failed || done.Error == nil || string(done.Result) != string(s.Result) {
		t.Fatalf("snapshot %+v, event %+v", s, done)
	}
}

func TestJobFailures(t *testing.T) {
	e, rec := newTestEngine(t)
	for name, tt := range map[string]struct {
		fn   Func
		code rpc.ErrorCode
		msg  string
	}{
		"rpc error":   {func(context.Context, *Job) (any, error) { return nil, rpc.NewError(rpc.CodeRefused, "no") }, rpc.CodeRefused, "no"},
		"plain error": {func(context.Context, *Job) (any, error) { return nil, errors.New("broke") }, rpc.CodeInternal, "broke"},
		"deadline":    {func(context.Context, *Job) (any, error) { return nil, context.DeadlineExceeded }, rpc.CodeTimeout, "deadline"},
		"panic":       {func(context.Context, *Job) (any, error) { panic("boom") }, rpc.CodeInternal, "test.fail panicked: boom"},
		"bad result":  {func(context.Context, *Job) (any, error) { return func() {}, nil }, rpc.CodeInternal, "encoding test.fail's result"},
	} {
		t.Run(name, func(t *testing.T) {
			snap := start(t, e, "test.fail", tt.fn)
			s := await(t, e, snap.JobID)
			if s.State != Failed || s.Error == nil || s.Error.Code != tt.code || !strings.Contains(s.Error.Message, tt.msg) || s.Result != nil {
				t.Errorf("job = %+v, error %+v", s, s.Error)
			}
			evs := rec.of(snap.JobID)
			if last := evs[len(evs)-1]; last.Kind != EventDone || last.State != Failed || last.Error == nil || last.Error.Code != tt.code {
				t.Errorf("done event = %+v", last)
			}
		})
	}
}

func TestCancel(t *testing.T) {
	e, rec := newTestEngine(t)
	stopped := make(chan struct{})
	snap := start(t, e, "test.block", func(ctx context.Context, o *Job) (any, error) {
		o.Log(Stdout, "waiting")
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	s, err := e.Cancel(context.Background(), snap.JobID, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if s.State != Canceled || !s.CancelRequested || s.Error != nil || s.EndedAt == nil {
		t.Errorf("canceled job = %+v", s)
	}
	select {
	case <-stopped:
	default:
		t.Error("the job's ctx wasn't canceled")
	}
	evs := rec.of(snap.JobID)
	if last := evs[len(evs)-1]; last.Kind != EventDone || last.State != Canceled {
		t.Errorf("done event = %+v", last)
	}
	// Canceling again changes nothing, and sends nothing.
	if again, err := e.Cancel(context.Background(), snap.JobID, time.Second); err != nil || again.State != Canceled || len(rec.of(snap.JobID)) != len(evs) {
		t.Errorf("canceling again = %+v, %v", again, err)
	}

	// A job that ended stays as it ended.
	done := start(t, e, "test.quick", func(context.Context, *Job) (any, error) { return "ok", nil })
	await(t, e, done.JobID)
	if s, _ := e.Cancel(context.Background(), done.JobID, time.Second); s.State != Succeeded || s.CancelRequested {
		t.Errorf("canceling a finished job = %+v", s)
	}

	// A job that finishes anyway once asked to stop succeeds.
	ignore := start(t, e, "test.stubborn", func(ctx context.Context, o *Job) (any, error) {
		<-ctx.Done()
		return "finished", nil
	})
	if s, _ := e.Cancel(context.Background(), ignore.JobID, 5*time.Second); s.State != Succeeded || !s.CancelRequested {
		t.Errorf("a job that finished anyway = %+v", s)
	}

	// A job slower to stop than the grace is still running, asked to stop.
	release := make(chan struct{})
	slow := start(t, e, "test.slow", func(ctx context.Context, o *Job) (any, error) {
		<-release
		return nil, ctx.Err()
	})
	if s, _ := e.Cancel(context.Background(), slow.JobID, 10*time.Millisecond); s.State != Running || !s.CancelRequested {
		t.Errorf("a slow cancel = %+v", s)
	}
	close(release)
	if s := await(t, e, slow.JobID); s.State != Canceled {
		t.Errorf("slow job ended as %s", s.State)
	}

	if _, err := e.Cancel(context.Background(), "job_nope", time.Second); code(err) != rpc.CodeNotFound {
		t.Errorf("Cancel(unknown) = %v", err)
	}
}

func TestAwait(t *testing.T) {
	e, _ := newTestEngine(t)
	release := make(chan struct{})
	defer close(release)
	snap := start(t, e, "test.block", func(ctx context.Context, o *Job) (any, error) {
		<-release
		return nil, nil
	})
	start := time.Now()
	s, err := e.Await(context.Background(), snap.JobID, 50*time.Millisecond)
	if err != nil || s.Done() || s.State != Running {
		t.Errorf("Await timing out = %+v, %v", s, err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("Await returned after %v, before its timeout", elapsed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Await(ctx, snap.JobID, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("Await with a canceled ctx = %v", err)
	}
	if _, err := e.Await(context.Background(), "job_nope", time.Second); code(err) != rpc.CodeNotFound {
		t.Errorf("Await(unknown) = %v", err)
	}
}

func TestShutdownCancelsJobs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	e := NewEngine(ctx, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	snap := start(t, e, "test.block", func(ctx context.Context, o *Job) (any, error) {
		close(started)
		<-ctx.Done()
		<-release // stopping takes a while
		return nil, ctx.Err()
	})
	<-started
	cancel()
	// A wait for a job that hasn't stopped yet ends with unavailable, even
	// on a context of its own.
	if _, err := e.Await(context.Background(), snap.JobID, time.Hour); code(err) != rpc.CodeUnavailable {
		t.Errorf("Await during shutdown = %v", err)
	}
	close(release)
	e.Wait()
	s, _ := e.Get(snap.JobID, false)
	if s.State != Canceled {
		t.Errorf("job after shutdown = %+v", s)
	}
	// A job that has ended still answers.
	if w, err := e.Await(context.Background(), snap.JobID, time.Hour); err != nil || w.State != Canceled {
		t.Errorf("Await for an ended job after shutdown = %+v, %v", w, err)
	}
	// Jobs can't start afterwards.
	if late, err := e.Start("test.late", func(context.Context, *Job) (any, error) {
		t.Error("a job ran after shutdown")
		return nil, nil
	}); code(err) != rpc.CodeUnavailable {
		t.Errorf("starting a job after shutdown = %+v, %v; want unavailable", late, err)
	}
}

func TestLogBounds(t *testing.T) {
	e, rec := newTestEngine(t)
	long := strings.Repeat("x", maxLine+100)
	snap := start(t, e, "test.chatty", func(ctx context.Context, o *Job) (any, error) {
		o.Log(Stdout, long)
		for i := range maxLogLines + 500 {
			o.Log(Stdout, fmt.Sprint("line ", i+2))
		}
		return nil, nil
	})
	s := await(t, e, snap.JobID)
	g, _ := e.Get(snap.JobID, true)
	if s.LogLines != maxLogLines+501 || len(g.Logs) != maxLogLines {
		t.Fatalf("logged %d, kept %d", s.LogLines, len(g.Logs))
	}
	if first, last := g.Logs[0], g.Logs[len(g.Logs)-1]; first.LineNo != 502 || first.Line != "line 502" || last.LineNo != maxLogLines+501 {
		t.Errorf("kept lines %+v to %+v", first, last)
	}
	if evs := rec.of(snap.JobID); len(evs[0].Line) != maxLine+len("…") || !strings.HasSuffix(evs[0].Line, "…") {
		t.Errorf("a long line was logged as %d bytes", len(evs[0].Line))
	}

	// Long lines are bounded by bytes, before lines.
	snap = start(t, e, "test.wide", func(ctx context.Context, o *Job) (any, error) {
		for range 300 {
			o.Log(Stdout, long[:maxLine])
		}
		return nil, nil
	})
	await(t, e, snap.JobID)
	g, _ = e.Get(snap.JobID, true)
	if want := maxLogBytes / maxLine; len(g.Logs) != want || g.Logs[len(g.Logs)-1].LineNo != 300 {
		t.Errorf("kept %d wide lines, want the last %d", len(g.Logs), want)
	}
}

func TestRetention(t *testing.T) {
	e, _ := newTestEngine(t)
	// The clock ticks a second each time it's read.
	var mu sync.Mutex
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	e.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
	e.keepFinished = 3
	quick := func() string {
		s := start(t, e, "test.quick", func(context.Context, *Job) (any, error) { return nil, nil })
		await(t, e, s.JobID)
		return s.JobID
	}
	// A long job that ends after many short ones is kept over them.
	finishLong := make(chan struct{})
	long := start(t, e, "test.long", func(context.Context, *Job) (any, error) { <-finishLong; return nil, nil })
	var ids []string
	for range 5 {
		ids = append(ids, quick())
	}
	close(finishLong)
	await(t, e, long.JobID)
	release := make(chan struct{})
	defer close(release)
	running := start(t, e, "test.block", func(context.Context, *Job) (any, error) { <-release; return nil, nil })

	var listed []string
	for _, s := range e.List("") {
		listed = append(listed, s.JobID)
	}
	// Newest first: the running job, then the last three to end.
	if want := []string{running.JobID, ids[4], ids[3], long.JobID}; !slices.Equal(listed, want) {
		t.Errorf("listed %v, want %v", listed, want)
	}
	for _, id := range ids[:3] {
		if _, err := e.Get(id, false); code(err) != rpc.CodeNotFound {
			t.Errorf("a job past the bound is still kept: %v", err)
		}
	}
	if only := e.List(Running); len(only) != 1 || only[0].JobID != running.JobID {
		t.Errorf("List(running) = %+v", only)
	}

	// A day on, finished jobs are forgotten, by every method; running ones
	// never are.
	mu.Lock()
	now = now.Add(keepFor + time.Minute)
	mu.Unlock()
	if _, err := e.Await(context.Background(), ids[4], time.Second); code(err) != rpc.CodeNotFound {
		t.Errorf("Await for a job a day old = %v", err)
	}
	if list := e.List(""); len(list) != 1 || list[0].JobID != running.JobID {
		t.Errorf("after a day, listed %+v", list)
	}
}

func TestProgressBounds(t *testing.T) {
	e, _ := newTestEngine(t)
	for _, tt := range []struct {
		in   float64
		want *float64
	}{
		{math.NaN(), nil},
		{math.Inf(1), new(100.0)},
		{math.Inf(-1), new(0.0)},
		{-5, new(0.0)},
		{150, new(100.0)},
		{42.5, new(42.5)},
	} {
		snap := start(t, e, "test.progress", func(ctx context.Context, o *Job) (any, error) {
			o.Progress("going", new(tt.in))
			return nil, nil
		})
		s := await(t, e, snap.JobID)
		if got := s.Progress.Percent; (got == nil) != (tt.want == nil) || got != nil && *got != *tt.want {
			t.Errorf("Progress(%v) kept %v", tt.in, got)
		}
		if _, err := json.Marshal(s); err != nil {
			t.Errorf("Progress(%v): the job doesn't marshal: %v", tt.in, err)
		}
	}
}

func TestInternalErrorsFailCanceledJobs(t *testing.T) {
	e, _ := newTestEngine(t)
	for name, tt := range map[string]struct {
		fn    func() (any, error)
		state State
		msg   string
	}{
		"panic":       {func() (any, error) { panic("boom") }, Failed, "panicked: boom"},
		"bad result":  {func() (any, error) { return func() {}, nil }, Failed, "encoding"},
		"plain error": {func() (any, error) { return nil, errors.New("stopped") }, Canceled, ""},
		"result":      {func() (any, error) { return "done anyway", nil }, Succeeded, ""},
	} {
		t.Run(name, func(t *testing.T) {
			snap := start(t, e, "test.cancel", func(ctx context.Context, o *Job) (any, error) {
				<-ctx.Done()
				return tt.fn()
			})
			e.Cancel(context.Background(), snap.JobID, 0)
			s := await(t, e, snap.JobID)
			if s.State != tt.state || tt.state == Failed && (s.Error == nil || s.Error.Code != rpc.CodeInternal || !strings.Contains(s.Error.Message, tt.msg)) {
				t.Errorf("job = %+v, error %+v", s, s.Error)
			}
		})
	}
}

func TestExec(t *testing.T) {
	e, rec := newTestEngine(t)
	snap := start(t, e, "test.exec", func(ctx context.Context, o *Job) (any, error) {
		return nil, o.Exec(ctx, "sh", "-c", `echo out1; echo err1 >&2; printf 'a\r\nb\n'; printf partial; exit 3`)
	})
	s := await(t, e, snap.JobID)
	if s.State != Failed || s.Error == nil || s.Error.Message != `sh -c echo out1; echo err1 >&2; printf 'a\r\nb\n'; printf partial; exit 3: exit status 3: err1` {
		t.Errorf("failed program = %+v, error %+v", s, s.Error)
	}
	g, _ := e.Get(snap.JobID, true)
	var got []string
	for _, l := range g.Logs {
		got = append(got, string(l.Stream)+":"+l.Line)
	}
	// stdout and stderr are read concurrently, so compare each stream's order.
	byStream := func(prefix string) []string {
		var out []string
		for _, l := range got {
			if strings.HasPrefix(l, prefix) {
				out = append(out, l)
			}
		}
		return out
	}
	if want := []string{"stdout:out1", "stdout:a", "stdout:b", "stdout:partial"}; !slices.Equal(byStream("stdout:"), want) {
		t.Errorf("stdout lines %v, want %v", byStream("stdout:"), want)
	}
	if want := []string{"stderr:err1"}; !slices.Equal(byStream("stderr:"), want) {
		t.Errorf("stderr lines %v", byStream("stderr:"))
	}
	if !strings.HasPrefix(got[0], "info:$ sh -c ") {
		t.Errorf("first line %q doesn't show the command", got[0])
	}
	if n := len(rec.of(snap.JobID)); n != len(got)+1 {
		t.Errorf("%d events for %d lines", n, len(got))
	}

	ok := start(t, e, "test.exec", func(ctx context.Context, o *Job) (any, error) {
		return "ran", o.Exec(ctx, "sh", "-c", "echo fine")
	})
	if s := await(t, e, ok.JobID); s.State != Succeeded || string(s.Result) != `"ran"` {
		t.Errorf("a program that succeeds = %+v", s)
	}

	missing := start(t, e, "test.exec", func(ctx context.Context, o *Job) (any, error) {
		return nil, o.Exec(ctx, "/nonexistent/program")
	})
	if s := await(t, e, missing.JobID); s.State != Failed || !strings.Contains(s.Error.Message, "program: ") {
		t.Errorf("a missing program = %+v", s.Error)
	}
}

func TestExecCancel(t *testing.T) {
	e, _ := newTestEngine(t)
	snap := start(t, e, "test.exec", func(ctx context.Context, o *Job) (any, error) {
		return nil, o.Exec(ctx, "sh", "-c", "echo started; exec sleep 30")
	})
	waitForLines(t, e, snap.JobID, 2)
	start := time.Now()
	s, err := e.Cancel(context.Background(), snap.JobID, 5*time.Second)
	if err != nil || s.State != Canceled {
		t.Errorf("canceling a program = %+v, %v", s, err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("canceling took %v", elapsed)
	}
}

func TestExecCancelKillsTheGroup(t *testing.T) {
	e, _ := newTestEngine(t)
	// sh waits on a child that keeps its output open: unless the child is
	// killed too, Exec waits out execGrace for the output to close.
	snap := start(t, e, "test.exec", func(ctx context.Context, o *Job) (any, error) {
		return nil, o.Exec(ctx, "sh", "-c", "sleep 100 & echo started; wait")
	})
	waitForLines(t, e, snap.JobID, 2)
	start := time.Now()
	s, err := e.Cancel(context.Background(), snap.JobID, 5*time.Second)
	if err != nil || s.State != Canceled {
		t.Errorf("canceling a program with a child = %+v, %v", s, err)
	}
	if elapsed := time.Since(start); elapsed >= execGrace/2 {
		t.Errorf("canceling took %v; the child kept the output open", elapsed)
	}
}

// waitForLines waits for job id to log n lines.
func waitForLines(t *testing.T, e *Engine, id string, n int) {
	t.Helper()
	testutil.WaitFor(t, 5*time.Second, func() bool {
		g, _ := e.Get(id, false)
		return g.LogLines >= n
	})
}

func TestExecCanceledFirst(t *testing.T) {
	e, _ := newTestEngine(t)
	ran := filepath.Join(t.TempDir(), "ran")
	snap := start(t, e, "test.exec", func(ctx context.Context, o *Job) (any, error) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return nil, o.Exec(ctx, "touch", ran)
	})
	if s := await(t, e, snap.JobID); s.State != Failed || !strings.Contains(s.Error.Message, "canceled") {
		t.Errorf("Exec on a canceled context = %+v", s)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("Exec ran a program on a canceled context")
	}
}

func TestUncancelable(t *testing.T) {
	e, _ := newTestEngine(t)
	marked := make(chan struct{})
	release := make(chan struct{})
	snap := start(t, e, "test.change", func(ctx context.Context, o *Job) (any, error) {
		o.SetUncancelable()
		o.SetUncancelable() // marking twice is harmless
		close(marked)
		<-release
		return "changed", nil
	})
	<-marked
	if s, err := e.Cancel(context.Background(), snap.JobID, time.Second); code(err) != rpc.CodeRefused {
		t.Errorf("canceling an uncancelable job = %+v, %v; want refused", s, err)
	}
	if s, _ := e.Get(snap.JobID, false); s.State != Running || s.CancelRequested {
		t.Errorf("after a refused cancel = %+v", s)
	}

	// Shutdown doesn't wait for it, and it ends as it would have.
	ctx, cancel := context.WithCancel(context.Background())
	e2 := NewEngine(ctx, nil)
	marked2 := make(chan struct{})
	release2 := make(chan struct{})
	snap2, err := e2.Start("test.change", func(ctx context.Context, o *Job) (any, error) {
		o.SetUncancelable()
		close(marked2)
		<-release2
		return "changed", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-marked2
	cancel()
	waited := make(chan struct{})
	go func() { e2.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait waited for an uncancelable job")
	}
	close(release2)
	close(release)
	testutil.WaitFor(t, 5*time.Second, func() bool {
		s, _ := e2.Get(snap2.JobID, false)
		return s.State == Succeeded
	})
	if s := await(t, e, snap.JobID); s.State != Succeeded {
		t.Errorf("uncancelable job ended as %+v", s)
	}
}

// TestTrySetUncancelable refuses to mark a job that job.cancel or shutdown
// already asked to stop, even when the job hasn't seen its ctx end yet.
func TestTrySetUncancelable(t *testing.T) {
	e, _ := newTestEngine(t)
	try := func(e *Engine, stop func(id string)) (bool, Snapshot) {
		t.Helper()
		ready := make(chan struct{})
		got := make(chan bool, 1)
		snap, err := e.Start("test.change", func(ctx context.Context, o *Job) (any, error) {
			<-ready
			ok := o.TrySetUncancelable()
			got <- ok
			if !ok {
				return nil, ctx.Err()
			}
			return "changed", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		stop(snap.JobID)
		close(ready)
		// The job reports before it ends, and stop may have shut e down.
		return <-got, ended(t, e, snap.JobID)
	}

	// Asked to stop just before marking: not marked, and canceled.
	ok, s := try(e, func(id string) {
		if _, err := e.Cancel(context.Background(), id, 0); err != nil {
			t.Fatal(err)
		}
	})
	if ok || s.State != Canceled {
		t.Errorf("after job.cancel: marked %v, job %+v", ok, s)
	}
	// Not asked: marked, and it ends as its job returns.
	ok, s = try(e, func(string) {})
	if !ok || s.State != Succeeded {
		t.Errorf("unasked: marked %v, job %+v", ok, s)
	}
	// The server shutting down just before marking: not marked.
	ctx, cancel := context.WithCancel(context.Background())
	e2 := NewEngine(ctx, nil)
	ok, s = try(e2, func(string) { cancel() })
	if ok || s.State != Canceled {
		t.Errorf("after shutdown: marked %v, job %+v", ok, s)
	}
	e2.Wait()
}

func TestLogPacing(t *testing.T) {
	e, rec := newTestEngine(t)
	e.logEvery = 10 * time.Millisecond
	const n = logBurst + 20
	begin := time.Now()
	snap := start(t, e, "test.paced", func(ctx context.Context, o *Job) (any, error) {
		for i := range n {
			o.Log(Stdout, fmt.Sprint(i))
		}
		return nil, nil
	})
	await(t, e, snap.JobID)
	// The burst goes at once; the rest one every logEvery.
	if took, least := time.Since(begin), 19*e.logEvery; took < least {
		t.Errorf("logging %d lines took %s, want at least %s", n, took, least)
	}
	var lines int
	for _, ev := range rec.of(snap.JobID) {
		if ev.Kind == EventLog {
			if ev.Topic() != LogTopic {
				t.Errorf("a log line's topic is %s", ev.Topic())
			}
			lines++
		} else if ev.Topic() != Topic {
			t.Errorf("a %s event's topic is %s", ev.Kind, ev.Topic())
		}
	}
	if lines != n {
		t.Errorf("published %d lines, want %d", lines, n)
	}

	// Once the job is asked to stop, it isn't paced.
	stopped := start(t, e, "test.stopped", func(ctx context.Context, o *Job) (any, error) {
		<-ctx.Done()
		for i := range 1000 {
			o.Log(Stdout, fmt.Sprint(i))
		}
		return nil, ctx.Err()
	})
	begin = time.Now()
	e.Cancel(context.Background(), stopped.JobID, 0)
	await(t, e, stopped.JobID)
	if took := time.Since(begin); took > 2*time.Second {
		t.Errorf("logging after cancel took %s", took)
	}
}

func TestLineWriter(t *testing.T) {
	e, _ := newTestEngine(t)
	snap := start(t, e, "test.lines", func(ctx context.Context, o *Job) (any, error) {
		w := o.Writer(Stdout)
		w.Write([]byte("par"))
		w.Write([]byte("tial\nnext\n\n"))
		w.Write([]byte(strings.Repeat("y", maxLine*3)))
		w.Write([]byte("\nend"))
		w.Close()
		w.Close()
		return nil, nil
	})
	await(t, e, snap.JobID)
	g, _ := e.Get(snap.JobID, true)
	var lines []string
	for _, l := range g.Logs {
		lines = append(lines, l.Line)
	}
	want := []string{"partial", "next", "", strings.Repeat("y", maxLine) + "…", "end"}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %q", lines)
	}
}

func TestMethods(t *testing.T) {
	e, _ := newTestEngine(t)
	reg := rpc.New(func(context.Context, string) bool { return true })
	Register(reg, e)
	release := make(chan struct{})
	defer close(release)
	snap := start(t, e, "test.block", func(context.Context, *Job) (any, error) { <-release; return nil, nil })

	call := func(method, params string) (json.RawMessage, error) {
		return reg.Call(context.Background(), method, json.RawMessage(params))
	}
	for name, tt := range map[string]struct {
		method, params string
		code           rpc.ErrorCode
		field          string
	}{
		"empty state":       {"job.list", `{"state": ""}`, rpc.CodeBadRequest, "state"},
		"bad state":         {"job.list", `{"state": "done"}`, rpc.CodeBadRequest, "state"},
		"unknown job":       {"job.get", `{"job_id": "job_nope"}`, rpc.CodeNotFound, "job_id"},
		"missing job_id":    {"job.get", `{}`, rpc.CodeBadRequest, "job_id"},
		"timeout_ms":        {"job.wait", `{"job_id": "` + snap.JobID + `", "timeout_ms": 1}`, rpc.CodeBadRequest, "timeout_ms"},
		"bad duration":      {"job.wait", `{"job_id": "` + snap.JobID + `", "timeout": "soon"}`, rpc.CodeBadRequest, "timeout"},
		"negative timeout":  {"job.wait", `{"job_id": "` + snap.JobID + `", "timeout": "-1s"}`, rpc.CodeBadRequest, "timeout"},
		"too long":          {"job.wait", `{"job_id": "` + snap.JobID + `", "timeout": "25h"}`, rpc.CodeBadRequest, "timeout"},
		"unknown wait":      {"job.wait", `{"job_id": "job_nope", "timeout": "1s"}`, rpc.CodeNotFound, "job_id"},
		"unknown cancel":    {"job.cancel", `{"job_id": "job_nope"}`, rpc.CodeNotFound, "job_id"},
		"unknown get field": {"job.get", `{"job_id": "x", "logs": true}`, rpc.CodeBadRequest, "logs"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := call(tt.method, tt.params)
			var e *rpc.Error
			if !errors.As(err, &e) || e.Data.Code != tt.code || e.Data.Field != tt.field {
				t.Errorf("%s %s = %v, want %s on %q", tt.method, tt.params, err, tt.code, tt.field)
			}
		})
	}

	raw, err := call("help.method", `{"method":"job.list"}`)
	var doc rpc.MethodDoc
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("help.method job.list = %s, %v", raw, err)
	}
	states := doc.Params.Properties["state"].Enum
	if !slices.Equal(states, []string{"running", "succeeded", "failed", "canceled", "unknown"}) {
		t.Fatalf("job.list state enum = %q", states)
	}
	for _, state := range states {
		if _, err := call("job.list", fmt.Sprintf(`{"state":%q}`, state)); err != nil {
			t.Errorf("job.list rejected advertised state %q: %v", state, err)
		}
	}

	result, err := call("job.wait", `{"job_id": "`+snap.JobID+`", "timeout": "10ms"}`)
	if err != nil {
		t.Fatal(err)
	}
	var w Waited
	if err := json.Unmarshal(result, &w); err != nil || w.Done || w.State != Running || w.JobID != snap.JobID {
		t.Errorf("job.wait timing out = %s", result)
	}
	if !strings.Contains(string(result), `"done":false`) {
		t.Errorf("job.wait doesn't say done false: %s", result)
	}
	result, err = call("job.list", `{"state": "running"}`)
	if err != nil || !strings.Contains(string(result), snap.JobID) {
		t.Errorf("job.list = %s, %v", result, err)
	}
	result, err = call("job.get", `{"job_id": "`+snap.JobID+`", "include_logs": true}`)
	if err != nil || !strings.Contains(string(result), `"state":"running"`) {
		t.Errorf("job.get = %s, %v", result, err)
	}
	// The catalog documents job.event.
	result, err = call("help.method", `{"method": "job.wait"}`)
	if err != nil || !strings.Contains(string(result), "job.event") {
		t.Errorf("job.wait's description doesn't mention job.event: %v", err)
	}
}

func TestStartExclusive(t *testing.T) {
	e, _ := newTestEngine(t)
	release := make(chan struct{})
	job := func(ctx context.Context, o *Job) (any, error) {
		<-release
		return nil, nil
	}
	first, err := e.StartExclusive("test.change", "machine", nil, job)
	if err != nil {
		t.Fatal(err)
	}
	// Another of the key fails, naming the running job, without its check.
	checked := false
	_, err = e.StartExclusive("test.other", "machine", func() error { checked = true; return nil }, job)
	if e := rpc.AsError(err); e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, first.JobID) || checked {
		t.Errorf("a second job of the key = %v (checked: %v), want unavailable naming %s", err, checked, first.JobID)
	}
	// Another key isn't held up.
	other, err := e.StartExclusive("test.change", "elsewhere", nil, func(context.Context, *Job) (any, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	await(t, e, other.JobID)
	// A failing check starts nothing.
	close(release)
	await(t, e, first.JobID)
	want := rpc.NewError(rpc.CodeRefused, "no")
	if _, err := e.StartExclusive("test.change", "machine", func() error { return want }, job); err != want {
		t.Errorf("a failing check = %v, want its error", err)
	}
	// The key is free once the job ends.
	again, err := e.StartExclusive("test.change", "machine", func() error { return nil }, job)
	if err != nil {
		t.Fatalf("after the job ended: %v", err)
	}
	await(t, e, again.JobID)
}

// TestStartExclusiveClosedEngine leaves the key free when a closed engine
// refuses the job.
func TestStartExclusiveClosedEngine(t *testing.T) {
	e := NewEngine(context.Background(), nil)
	e.Wait()
	for range 2 {
		_, err := e.StartExclusive("test.change", "machine", nil, func(context.Context, *Job) (any, error) {
			t.Error("the job ran on a closed engine")
			return nil, nil
		})
		if e := rpc.AsError(err); e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, "shutting down") {
			t.Fatalf("StartExclusive = %v; want unavailable, shutting down", err)
		}
	}
}

type observed struct {
	Changed int `json:"changed"`
}

func (v observed) HistoryResult() any { return v }

func TestHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	now := time.Now()
	open := func() *Engine {
		e, _ := newTestEngine(t)
		e.keepFinished = 2
		e.now = func() time.Time { return now }
		e.Restore(path, "host", func(err error) { t.Error(err) })
		return e
	}
	e := open()
	var last string
	for i := range 3 {
		now = now.Add(time.Minute)
		s := start(t, e, "mise.upgrade", func(ctx context.Context, o *Job) (any, error) {
			b, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(b), o.ID()) {
				t.Error("missing acceptance before change", err)
			}
			o.Logf("raw-output")
			o.Progress("raw-output", nil)
			return observed{i}, fmt.Errorf("raw-output")
		})
		last = s.JobID
		await(t, e, last)
	}
	log := start(t, e, "service.logs", func(context.Context, *Job) (any, error) { return nil, nil })
	await(t, e, log.JobID)
	e.Wait()
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "raw-output") || strings.Contains(string(b), "service.logs") {
		t.Fatalf("history %s %v", b, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("permissions %v %v", st, err)
	}
	e = open()
	list := e.List("")
	if len(list) != 2 || list[0].JobID != last || !list[0].LogsUnavailable || list[0].LogLines != 0 || list[0].Progress != nil || list[0].State != Failed || string(list[0].Result) != `{"changed":2}` {
		t.Fatalf("list %+v", list)
	}
	now = now.Add(24 * time.Hour)
	if len(e.List("")) != 0 {
		t.Fatal("expired jobs visible")
	}
	e.Wait()
	if got := open().List(""); len(got) > 0 {
		t.Fatalf("expired jobs restored: %v", got)
	}
}

func TestHistoryAdmissionFailsClosed(t *testing.T) {
	e, _ := newTestEngine(t)
	path := filepath.Join(t.TempDir(), "jobs.json")
	e.Restore(path, "host", func(error) {})
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	_, err := e.Start("os.reboot", func(context.Context, *Job) (any, error) { t.Error("dispatched on failed write"); return nil, nil })
	if code(err) != rpc.CodeUnavailable || len(e.List("")) != 0 {
		t.Fatalf("admission %v", err)
	}
}

func TestHistoryUnreadable(t *testing.T) {
	e, _ := newTestEngine(t)
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	e.Restore(path, "host", func(error) {})
	reg := rpc.New(func(context.Context, string) bool { return true })
	Register(reg, e)
	for name, params := range map[string]string{"job.list": "{}", "job.wait": `{"job_id":"job_test"}`} {
		if _, err := reg.Call(t.Context(), name, json.RawMessage(params)); code(err) != rpc.CodeUnavailable {
			t.Fatalf("%s on unreadable history: %v", name, err)
		}
	}
	if _, err := e.Start("os.reboot", func(context.Context, *Job) (any, error) { t.Error("dispatched on unreadable history"); return nil, nil }); code(err) != rpc.CodeUnavailable {
		t.Fatalf("admission %v", err)
	}
}

func TestPendingVerificationHasNoOldVerdict(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	rec := &recorder{}
	e := NewEngine(ctx, rec.publish)
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := e.Restore(path, "host", func(err error) { t.Error(err) }); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	s := start(t, e, "os.reboot", func(ctx context.Context, o *Job) (any, error) {
		err := o.Expect(Verification{PreviousBoot: "old", VerifyBy: time.Now().Add(time.Minute)})
		close(ready)
		if err != nil {
			return nil, err
		}
		<-ctx.Done()
		return nil, ErrUnverified
	})
	<-ready
	stop()
	e.Wait()
	if events := rec.of(s.JobID); len(events) != 0 {
		t.Fatalf("old server emitted %v", events)
	}
	if _, err := e.Await(t.Context(), s.JobID, time.Second); code(err) != rpc.CodeUnavailable {
		t.Fatalf("old wait %v", err)
	}
	later, _ := newTestEngine(t)
	later.now = func() time.Time { return time.Now().Add(time.Hour) }
	later.RegisterVerifier(s.Kind, func(context.Context, *Verification) (State, HistoricalResult, string) {
		t.Error("unrelated boot used as evidence")
		return Succeeded, nil, ""
	})
	if err := later.Restore(path, "host", func(err error) { t.Error(err) }); err != nil {
		t.Fatal(err)
	}
	got, err := later.Get(s.JobID, false)
	if err != nil || got.State != Unknown || !strings.Contains(got.Error.Message, "expired") {
		t.Fatalf("expired verification %+v %v", got, err)
	}
}

// An interrupted worker may return an error or a nominal success. Neither
// establishes the outcome of the change. Keep any safe partial result.
func TestHistoryShutdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"canceled worker", context.Canceled},
		{"worker returned success", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.json")
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			rec := &recorder{}
			e := NewEngine(ctx, rec.publish)
			warn := func(err error) { t.Error(err) }
			if err := e.Restore(path, "host", warn); err != nil {
				t.Fatal(err)
			}
			ready := make(chan struct{})
			s := start(t, e, "mise.upgrade", func(ctx context.Context, o *Job) (any, error) {
				close(ready)
				<-ctx.Done()
				return observed{1}, tc.err
			})
			<-ready
			stop()
			e.Wait()
			events := rec.of(s.JobID)
			old := await(t, e, s.JobID)
			next, _ := newTestEngine(t)
			if err := next.Restore(path, "host", warn); err != nil {
				t.Fatal(err)
			}
			got := await(t, next, s.JobID)
			if len(events) != 1 || events[0].Kind != EventDone || events[0].State != Unknown || events[0].Error == nil || string(events[0].Result) != `{"changed":1}` {
				t.Fatalf("completion events %+v", events)
			}
			for _, snap := range []Snapshot{old, got} {
				if snap.JobID != s.JobID || snap.State != Unknown || snap.CancelRequested || snap.EndedAt == nil || snap.Error == nil || *snap.Error != *events[0].Error || string(snap.Result) != string(events[0].Result) {
					t.Fatalf("wait %+v disagrees with event %+v", snap, events[0])
				}
			}
			if !got.EndedAt.Equal(*old.EndedAt) {
				t.Fatalf("replacement changed verdict time %v to %v", old.EndedAt, got.EndedAt)
			}
		})
	}
}

// Inject cancellation after finish has recorded the worker's actual
// completion in memory, just as prune is about to flush that record.
func TestHistoryShutdownDuringCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	rec := &recorder{}
	e := NewEngine(ctx, rec.publish)
	warn := func(err error) { t.Error(err) }
	if err := e.Restore(path, "host", warn); err != nil {
		t.Fatal(err)
	}
	e.now = func() time.Time {
		for _, s := range e.history.records {
			if s.State == Succeeded {
				stop()
			}
		}
		return time.Now()
	}
	s := start(t, e, "mise.upgrade", func(context.Context, *Job) (any, error) { return observed{1}, nil })
	e.Wait()
	if ctx.Err() == nil {
		t.Fatal("shutdown did not overlap completion")
	}
	events := rec.of(s.JobID)
	old := await(t, e, s.JobID)
	next, _ := newTestEngine(t)
	if err := next.Restore(path, "host", warn); err != nil {
		t.Fatal(err)
	}
	got := await(t, next, s.JobID)
	if len(events) != 1 || events[0].Kind != EventDone || events[0].State != Succeeded || old.State != Succeeded || got.State != Succeeded || string(got.Result) != `{"changed":1}` {
		t.Fatalf("events %+v, old %+v, recovered %+v", events, old, got)
	}
}

func TestCheckpointFailureAfterDispatch(t *testing.T) {
	e, _ := newTestEngine(t)
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := e.Restore(path, "host", func(error) {}); err != nil {
		t.Fatal(err)
	}
	s := start(t, e, "fleet.tools.upgrade", func(ctx context.Context, o *Job) (any, error) {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, err
		}
		return observed{1}, o.Checkpoint(observed{1})
	})
	got := await(t, e, s.JobID)
	if got.State != Failed || got.Error == nil || got.Error.Code != rpc.CodeUnavailable || strings.Contains(got.Error.Message, "restart") || strings.Contains(got.Error.Message, "No change") || string(got.Result) != `{"changed":1}` {
		t.Fatalf("checkpoint result %s error %+v", got.Result, got.Error)
	}
}

func TestWaitForIdle(t *testing.T) {
	e, _ := newTestEngine(t)
	hold, release := make(chan struct{}), make(chan struct{})
	idle := make(chan struct{})
	prior := start(t, e, "mise.upgrade", func(ctx context.Context, o *Job) (any, error) {
		select {
		case <-hold:
		case <-ctx.Done():
		}
		return nil, nil
	})
	update := start(t, e, "service.update", func(ctx context.Context, o *Job) (any, error) {
		if err := o.WaitForIdle(ctx); err != nil {
			return nil, err
		}
		close(idle)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, nil
	})
	testutil.WaitFor(t, time.Second, func() bool { snap, _ := e.Get(update.JobID, false); return snap.LogLines > 0 })
	select {
	case <-idle:
		t.Fatal("overlapped a change")
	default:
	}
	close(hold)
	await(t, e, prior.JobID)
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("did not drain")
	}
	fn := func(context.Context, *Job) (any, error) { return nil, nil }
	if _, err := e.Start("mise.upgrade", fn); err == nil {
		t.Fatal("admitted a change during update")
	}
	close(release)
	await(t, e, update.JobID)
	await(t, e, start(t, e, "mise.upgrade", fn).JobID)
}
