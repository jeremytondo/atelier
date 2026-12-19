package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// stepsParams are test.steps's params.
type stepsParams struct {
	Steps   int  `json:"steps"`
	DelayMS int  `json:"delay_ms,omitempty"`
	Fail    bool `json:"fail,omitempty"`
	// Block keeps logging a tick each delay after the steps, until canceled.
	Block bool `json:"block,omitempty"`
}

// jobServer runs a test server with test.steps, a mock multi-step job method
// that exists only in tests. Its job sends the job's ID on the returned
// channel when its ctx is canceled.
func jobServer(t *testing.T) (*testserver.Server, <-chan string) {
	t.Helper()
	ts := startServer(t)
	stopped := make(chan string, 16)
	rpc.Register(ts.Registry(), rpc.Spec{Name: "test.steps", Summary: "Run a mock multi-step job.", Safety: rpc.Mutating},
		func(_ context.Context, p stepsParams) (job.Snapshot, error) {
			delay := time.Duration(p.DelayMS) * time.Millisecond
			return ts.Jobs().Start("test.steps", func(ctx context.Context, o *job.Job) (any, error) {
				pause := func() bool {
					select {
					case <-ctx.Done():
						stopped <- o.ID()
						return false
					case <-time.After(delay):
						return true
					}
				}
				for i := 1; i <= p.Steps; i++ {
					if !pause() {
						return nil, ctx.Err()
					}
					o.Log(job.Stdout, fmt.Sprintf("step %d", i))
					o.Progress(fmt.Sprintf("step %d of %d", i, p.Steps), new(float64(i*100/p.Steps)))
					if p.Fail && i == 2 {
						o.Log(job.Stderr, "something broke")
						return nil, rpc.NewError(rpc.CodeRefused, "step 2 broke")
					}
				}
				for i := 1; p.Block; i++ {
					if !pause() {
						return nil, ctx.Err()
					}
					o.Log(job.Stdout, fmt.Sprintf("tick %d", i))
				}
				return map[string]int{"steps": p.Steps}, nil
			})
		})
	return ts, stopped
}

// startJob starts a test.steps job through the CLI and returns its ID.
func startJob(t *testing.T, ts *testserver.Server, p stepsParams) string {
	t.Helper()
	params, _ := json.Marshal(p)
	stdout, stderr, code := cli(t, "", "--endpoint", "unix://"+ts.Socket, "api", "call", "test.steps", string(params))
	if code != 0 {
		t.Fatalf("starting test.steps: exit %d: %s", code, stderr)
	}
	var s job.Snapshot
	oneLine(t, stdout, &s)
	if s.State != job.Running || s.JobID == "" || s.Kind != "test.steps" {
		t.Fatalf("test.steps returned %s", stdout)
	}
	return s.JobID
}

func TestJobWaitSucceeds(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	id := startJob(t, ts, stepsParams{Steps: 3, DelayMS: 20})
	stdout, stderr, code := cli(t, "", "--endpoint", host, "job", "wait", id, "--timeout=10s", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var w job.Waited
	oneLine(t, stdout, &w)
	if !w.Done || w.JobID != id || w.State != job.Succeeded || string(w.Result) != `{"steps":3}` || w.LogLines != 3 || w.EndedAt == nil || w.Progress == nil || *w.Progress.Percent != 100 {
		t.Errorf("job wait = %s", stdout)
	}

	// The wait may take longer than --request-timeout, which only bounds what comes
	// on top of timeout.
	id = startJob(t, ts, stepsParams{Steps: 4, DelayMS: 150})
	start := time.Now()
	stdout, stderr, code = cli(t, "", "--endpoint", host, "--request-timeout", "200ms", "job", "wait", id, "--timeout=10s", "--json")
	if code != 0 {
		t.Fatalf("waiting longer than --request-timeout: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &w)
	if !w.Done || w.State != job.Succeeded || time.Since(start) < 400*time.Millisecond {
		t.Errorf("job wait = %s after %v", stdout, time.Since(start))
	}
}

func TestJobWaitContract(t *testing.T) {
	ts, _ := jobServer(t)
	// No progress or changing timestamps between the two reads.
	id := startJob(t, ts, stepsParams{Block: true, DelayMS: 60000})
	host := "unix://" + ts.Socket
	params := fmt.Sprintf(`{"job_id":%q,"timeout":"0s"}`, id)
	raw := peerPOST(t, host, "job.wait", params).Result
	out, detail, code := cli(t, "", "--endpoint", host, "job", "wait", id, "--timeout=0s", "--json")
	if code != 10 || detail != "" {
		t.Fatal(code, out, detail)
	}
	testutil.SameJSON(t, "running wait", []byte(out), string(raw))
	if out, detail, code := cli(t, "", "job", "wait", "--help"); code != 0 || !strings.Contains(out, "default is 30s") || strings.Contains(out, "10m") {
		t.Fatal(code, out, detail)
	}
	// Observe the requested timeout without waiting thirty seconds.
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method != "job.wait" {
			next.ServeHTTP(w, r)
			return
		}
		var req struct {
			ID     json.RawMessage
			Params struct{ Timeout string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		d, err := time.ParseDuration(req.Params.Timeout)
		if err != nil || d < 29*time.Second || d > 30*time.Second {
			t.Errorf("default timeout %q", req.Params.Timeout)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, raw)
	})
	text, _, code := cli(t, "", "--endpoint", proxy.host, "job", "wait", id)
	get, detail, exit := cli(t, "", "--endpoint", host, "job", "get", id)
	if code != 10 || exit != 0 || text != get || !strings.Contains(text, id) || !strings.Contains(text, ts.Jobs().List("")[0].HostID) {
		t.Fatal(code, text, exit, get, detail)
	}
}

func TestJobWaitTimeoutAndCancel(t *testing.T) {
	ts, stopped := jobServer(t)
	host := "unix://" + ts.Socket
	id := startJob(t, ts, stepsParams{Steps: 1, DelayMS: 10, Block: true})

	// timeout passes: exit 10, with the running job on stdout.
	start := time.Now()
	stdout, stderr, code := cli(t, "", "--endpoint", host, "job", "wait", id, "--timeout=100ms", "--json")
	if code != 10 || stderr != "" {
		t.Fatalf("exit %d, stderr %q; want 10 and nothing", code, stderr)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("timeout 100ms waited %v", elapsed)
	}
	var w job.Waited
	oneLine(t, stdout, &w)
	if w.Done || w.State != job.Running || w.JobID != id || w.EndedAt != nil {
		t.Errorf("job wait timing out = %s", stdout)
	}
	if !strings.Contains(stdout, `"done":false`) {
		t.Errorf("job wait doesn't say done false: %s", stdout)
	}
	_, stderr, code = cli(t, "", "--endpoint", host, "job", "wait", id, "--timeout=0s")
	if code != 10 || !strings.Contains(stderr, "job "+id+" is still running after timeout 0s on "+host) {
		t.Errorf("timeout 0s without --json: exit %d, stderr %q", code, stderr)
	}

	// job cancel stops the job.
	stdout, stderr, code = cli(t, "", "--endpoint", host, "job", "cancel", id, "--json")
	if code != 0 {
		t.Fatalf("job cancel: exit %d: %s", code, stderr)
	}
	var s job.Snapshot
	oneLine(t, stdout, &s)
	if s.State != job.Canceled || !s.CancelRequested || s.Error != nil {
		t.Errorf("job cancel = %s", stdout)
	}
	select {
	case got := <-stopped:
		if got != id {
			t.Errorf("stopped %s, want %s", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job's ctx wasn't canceled")
	}
	stdout, stderr, code = cli(t, "", "--endpoint", host, "job", "wait", id, "--json")
	if code != 9 || stderr != "" {
		t.Errorf("waiting for a canceled job: exit %d, stderr %q", code, stderr)
	}
	oneLine(t, stdout, &w)
	if !w.Done || w.State != job.Canceled {
		t.Errorf("job wait = %s", stdout)
	}
	// Canceling again changes nothing.
	stdout, _, code = cli(t, "", "--endpoint", host, "job", "cancel", id)
	if code != 0 || !strings.Contains(stdout, "State      canceled\n") {
		t.Errorf("canceling again: exit %d:\n%s", code, stdout)
	}
}

func TestJobWaitFails(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	id := startJob(t, ts, stepsParams{Steps: 3, DelayMS: 10, Fail: true})
	stdout, stderr, code := cli(t, "", "--endpoint", host, "job", "wait", id, "--timeout=10s", "--json")
	if code != 8 || stderr != "" {
		t.Fatalf("exit %d, stderr %q; want 8", code, stderr)
	}
	var w job.Waited
	oneLine(t, stdout, &w)
	if !w.Done || w.State != job.Failed || w.Error == nil || w.Error.Code != rpc.CodeRefused || w.Error.Message != "step 2 broke" || w.Result != nil {
		t.Errorf("job wait = %s", stdout)
	}
	_, stderr, code = cli(t, "", "--endpoint", host, "job", "wait", id)
	if code != 8 || stderr != "atelier: job "+id+" failed: refused: step 2 broke\n" {
		t.Errorf("without --json: exit %d, stderr %q", code, stderr)
	}
}

func TestJobWaitConnectTimeout(t *testing.T) {
	// A server that accepts connections but never answers the TLS handshake.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	// Connecting gets --request-timeout, not timeout on top of it.
	start := time.Now()
	stdout, stderr, code := cli(t, "", "--endpoint", "https://"+ln.Addr().String(), "--request-timeout", "200ms", "job", "wait", "job_x", "--timeout=1m")
	if code != 6 || stdout != "" || !strings.Contains(stderr, "didn't answer in time") || !strings.Contains(stderr, "job wait job_x --timeout 1m") {
		t.Errorf("exit %d, stdout %q, stderr %q; want 6, a timeout", code, stdout, stderr)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("connecting took %v", elapsed)
	}
}

func TestOpErrors(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	for name, tt := range map[string]struct {
		args []string
		code int
		want string
	}{
		"wait unknown":     {[]string{"job", "wait", "job_nope"}, 3, "not_found"},
		"get unknown":      {[]string{"job", "get", "job_nope"}, 3, "not_found"},
		"logs unknown":     {[]string{"job", "logs", "job_nope"}, 3, "not_found"},
		"follow unknown":   {[]string{"job", "logs", "-f", "job_nope"}, 3, "not_found"},
		"cancel unknown":   {[]string{"job", "cancel", "job_nope"}, 3, "not_found"},
		"empty state":      {[]string{"job", "list", "--state="}, 2, "bad_request"},
		"bad state":        {[]string{"job", "list", "--state=done"}, 2, "bad_request"},
		"negative timeout": {[]string{"job", "wait", "job_x", "--timeout=-1s"}, 2, "timeout can't be negative"},
		"timeout too long": {[]string{"job", "wait", "job_x", "--timeout=25h"}, 2, "timeout can't be longer"},
		"no job ID":        {[]string{"job", "wait"}, 2, "bad_request"},
		"unknown sub":      {[]string{"job", "nope"}, 2, "unknown command"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := cli(t, "", append([]string{"--endpoint", host}, tt.args...)...)
			if code != tt.code || stdout != "" || !strings.Contains(stderr, tt.want) {
				t.Errorf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, tt.code, tt.want)
			}
		})
	}
}

func TestJobGetListLogs(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	id := startJob(t, ts, stepsParams{Steps: 3})
	if _, _, code := cli(t, "", "--endpoint", host, "job", "wait", id, "--json"); code != 0 {
		t.Fatalf("job wait: exit %d", code)
	}

	stdout, stderr, code := cli(t, "", "--endpoint", host, "job", "get", id, "--json")
	if code != 0 {
		t.Fatalf("job get: exit %d: %s", code, stderr)
	}
	var s job.Snapshot
	oneLine(t, stdout, &s)
	if s.State != job.Succeeded || s.Logs != nil {
		t.Errorf("job get = %s", stdout)
	}
	stdout, _, code = cli(t, "", "--endpoint", host, "job", "get", id, "--include-logs=true")
	for _, want := range []string{"Job ID     " + id + "\n", "State      succeeded\n", "Progress   step 3 of 3 (100%)\n", `Result     {"steps":3}` + "\n", "\nstep 1\nstep 2\nstep 3\n"} {
		if code != 0 || !strings.Contains(stdout, want) {
			t.Errorf("job get --logs doesn't say %q:\n%s", want, stdout)
		}
	}

	stdout, _, code = cli(t, "", "--endpoint", host, "job", "list", "--state=succeeded", "--json")
	var list job.List
	oneLine(t, stdout, &list)
	if code != 0 || len(list.Jobs) != 1 || list.Jobs[0].JobID != id {
		t.Errorf("job list --json = %s", stdout)
	}
	stdout, _, _ = cli(t, "", "--endpoint", host, "job", "list", "--state=running")
	if stdout != "JOB_ID  KIND  STATE  STARTED\n" {
		t.Errorf("job list --state running:\n%s", stdout)
	}
	stdout, _, _ = cli(t, "", "--endpoint", host, "job", "list")
	if !strings.Contains(stdout, id+"  test.steps  succeeded  ") {
		t.Errorf("job list:\n%s", stdout)
	}

	stdout, _, code = cli(t, "", "--endpoint", host, "job", "logs", id)
	if code != 0 || stdout != "step 1\nstep 2\nstep 3\n" {
		t.Errorf("job logs: exit %d:\n%s", code, stdout)
	}
	stdout, _, code = cli(t, "", "--endpoint", host, "job", "logs", id, "--json")
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if code != 0 || len(lines) != 3 {
		t.Fatalf("job logs --json: exit %d:\n%s", code, stdout)
	}
	var l job.LogLine
	if err := json.Unmarshal([]byte(lines[2]), &l); err != nil || l.LineNo != 3 || l.Stream != job.Stdout || l.Line != "step 3" || l.Time.IsZero() {
		t.Errorf("job logs --json line = %s", lines[2])
	}
}

func TestJobLogsInterrupt(t *testing.T) {
	ts, _ := jobServer(t)
	build := buildCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	host := "unix://" + ts.Socket
	id := startJob(t, ts, stepsParams{Block: true, DelayMS: 20})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := build(ctx, "--endpoint", host, "job", "logs", id, "-f", "--json")
	var out, stderr lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	testutil.WaitFor(t, 5*time.Second, func() bool { return strings.Contains(out.String(), "tick ") })
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("interrupted log view: %v, stderr %q", err, stderr.String())
	}
	var reply struct{ Error rpc.Error }
	oneLine(t, stderr.String(), &reply)
	if reply.Error.Data.JobID != id || reply.Error.Data.Target != host || reply.Error.Data.HostID == "" {
		t.Fatalf("missing recovery information: %s", stderr.String())
	}
	if jobs := ts.Jobs().List(job.Running); len(jobs) != 1 || jobs[0].JobID != id || jobs[0].CancelRequested {
		t.Fatalf("log viewer disturbed job: %+v", jobs)
	}
}

func TestPrivateJobLogsFollow(t *testing.T) {
	ts, _ := jobServer(t)
	run := compiledCLI(t, ts.Socket) // Bounds each invocation, including the terminal event wait.
	ts.Jobs().Restrict("test.steps", func(context.Context, json.RawMessage) bool { return true })
	id := startJob(t, ts, stepsParams{Steps: 4, DelayMS: 250})
	stdout, stderr, code := run(t, "job", "logs", id, "-f")
	if code != 0 || stderr != "" || stdout != "step 1\nstep 2\nstep 3\nstep 4\n" {
		t.Fatalf("private follow: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	ts.Jobs().Restrict("test.steps", func(context.Context, json.RawMessage) bool { return false })
	stdout, stderr, code = run(t, "job", "logs", id, "-f")
	if code != 5 || stdout != "" || !strings.Contains(stderr, "another caller") {
		t.Fatalf("unauthorized follow: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

func TestJobLogsFollow(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket

	// Following from the start, while the job runs: each line once, in order.
	id := startJob(t, ts, stepsParams{Steps: 6, DelayMS: 30})
	stdout, stderr, code := cli(t, "", "--endpoint", host, "job", "logs", id, "-f", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("job logs -f: exit %d: %s", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("job logs -f printed %d lines:\n%s", len(lines), stdout)
	}
	for i, line := range lines {
		var l job.LogLine
		if err := json.Unmarshal([]byte(line), &l); err != nil || l.LineNo != i+1 || l.Line != fmt.Sprintf("step %d", i+1) {
			t.Errorf("line %d = %s", i+1, line)
		}
	}

	// Following a failed job exits as job wait would.
	id = startJob(t, ts, stepsParams{Steps: 3, DelayMS: 20, Fail: true})
	stdout, stderr, code = cli(t, "", "--endpoint", host, "job", "logs", id, "-f")
	if code != 8 || stdout != "step 1\nstep 2\nsomething broke\n" || stderr != "atelier: job "+id+" failed: refused: step 2 broke\n" {
		t.Errorf("following a failing job: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	// Following a job that has ended prints its log and exits at once.
	stdout, _, code = cli(t, "", "--endpoint", host, "job", "logs", id, "-f", "--json")
	if code != 8 || strings.Count(stdout, "\n") != 3 {
		t.Errorf("following an ended job: exit %d:\n%s", code, stdout)
	}
}

// TestJobEventsNDJSON streams a running job's events with atelier events, as
// NDJSON, then cancels it and sees its done event.
func TestJobEventsNDJSON(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	var stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"events", "--endpoint", host, "--topic", "job.*", "--json"}, strings.NewReader(""), pw, &stderr)
		pw.Close()
	}()
	// The job ticks until canceled, so its events reach the stream whenever
	// the subscription starts.
	id := startJob(t, ts, stepsParams{DelayMS: 20, Block: true})

	lines := bufio.NewScanner(pr)
	next := func() (rpc.Event, job.Event) {
		t.Helper()
		if !lines.Scan() {
			t.Fatalf("stream ended early: %v; stderr: %s", lines.Err(), stderr.String())
		}
		var ev rpc.Event
		if err := json.Unmarshal(lines.Bytes(), &ev); err != nil {
			t.Fatalf("line %q isn't JSON: %v", lines.Text(), err)
		}
		var data job.Event
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("event data %s: %v", ev.Data, err)
		}
		if ev.Topic != data.Topic() || data.JobID != id {
			t.Fatalf("event %s", lines.Text())
		}
		return ev, data
	}
	var lineNo int
	var seq uint64
	for i := range 3 {
		ev, data := next()
		if data.Kind != job.EventLog || data.Stream != job.Stdout || data.Line != fmt.Sprintf("tick %d", data.LineNo) {
			t.Errorf("event %d = %+v", i, data)
		}
		if i > 0 && (data.LineNo != lineNo+1 || ev.Seq != seq+1) {
			t.Errorf("event %d: line_no %d after %d, seq %d after %d", i, data.LineNo, lineNo, ev.Seq, seq)
		}
		lineNo, seq = data.LineNo, ev.Seq
		// Each line arrives while the stream runs: it was flushed.
		select {
		case err := <-done:
			t.Fatalf("events ended early: %v", err)
		default:
		}
	}

	if _, stderr, code := cli(t, "", "--endpoint", host, "job", "cancel", id); code != 0 {
		t.Fatalf("job cancel: exit %d: %s", code, stderr)
	}
	for {
		_, data := next()
		if data.Kind == job.EventLog {
			continue
		}
		if data.Kind != job.EventDone || data.State != job.Canceled || data.Error != nil || data.Result != nil {
			t.Errorf("last event = %+v", data)
		}
		break
	}
	cancel()
	go io.Copy(io.Discard, pr)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("events = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("events didn't stop")
	}
}

// TestPrintLogsEscapes escapes control characters in log lines printed to
// a terminal, and leaves piped and JSON output as it is.
func TestPrintLogsEscapes(t *testing.T) {
	saved := outputIsTerminal
	t.Cleanup(func() { outputIsTerminal = saved })
	lines := []job.LogLine{{LineNo: 1, Line: "\x1b]0;pwned\x07\x1b[31mred\tok\r\u009b2J ✓"}}
	for _, tc := range []struct {
		terminal, json bool
		want           string
	}{
		{true, false, `\x1b]0;pwned\x07\x1b[31mred` + "\tok" + `\x0d\x9b2J ✓` + "\n"},
		{false, false, lines[0].Line + "\n"},
		{true, true, `"line":"\u001b]0;pwned\u0007\u001b[31mred\tok\r` + "\u009b" + `2J ✓"`},
	} {
		outputIsTerminal = func(any) bool { return tc.terminal }
		var out strings.Builder
		if err := printLogs(&out, tc.json, lines); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("terminal %v, json %v: printed %q, want %q", tc.terminal, tc.json, out.String(), tc.want)
		}
	}
}

func TestJobContractRejectsLegacyArguments(t *testing.T) {
	ts, _ := jobServer(t)
	for _, args := range [][]string{{"op", "list"}, {"job", "list", "state=running"}, {"job", "get", "job_id=job_123"}, {"job", "wait", "job_123", "--for", "1s"}, {"job", "logs", "job_id=job_123"}} {
		if _, _, code := cli(t, "", append([]string{"--endpoint", "unix://" + ts.Socket}, args...)...); code == 0 || code == 3 {
			t.Errorf("accepted %v", args)
		}
	}
	if _, err := ts.Registry().Call(t.Context(), "op.list", nil); err == nil {
		t.Fatal("obsolete method registered")
	}
}

func TestInterruptedJobSurvivesRestart(t *testing.T) {
	ts, _ := jobServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events, err := testclient.New(t, ts).Subscribe(ctx, []string{job.Topic, job.LogTopic})
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()
	id := startJob(t, ts, stepsParams{Block: true, DelayMS: 20})
	first, err := events.Next(ctx)
	var tick job.Event
	if err != nil || json.Unmarshal(first.Data, &tick) != nil || tick.JobID != id || tick.Kind != job.EventLog {
		t.Fatalf("first event %s, %v", first.Data, err)
	}
	// Shutdown can close the socket before delivery. Any verdict that does
	// reach a subscriber must agree with both the old waiter and the new CLI.
	stopped := make(chan error, 1)
	go func() { stopped <- ts.Shutdown(ctx) }()
	for {
		ev, err := events.Next(ctx)
		if err != nil {
			break
		}
		var data job.Event
		if json.Unmarshal(ev.Data, &data) != nil || data.JobID != id || data.Kind == job.EventDone && data.State != job.Unknown {
			t.Errorf("unexpected event during shutdown: %s", ev.Data)
		}
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	old, err := ts.Jobs().Await(ctx, id, 0)
	if err != nil || old.JobID != id || old.State != job.Unknown || old.Error == nil || old.EndedAt == nil {
		t.Fatalf("old waiter %+v, %v", old, err)
	}
	again := testserver.StartWith(t, testserver.Options{Dir: ts.Dir})
	out, stderr, code := cli(t, "", "--endpoint", "unix://"+again.Socket, "job", "wait", id, "--json")
	var w job.Waited
	oneLine(t, out, &w)
	if code != 11 || stderr != "" || !w.Done || w.State != job.Unknown || w.Error == nil || w.JobID != id || w.EndedAt == nil || !w.LogsUnavailable {
		t.Fatalf("exit %d %s %s", code, out, stderr)
	}
	if w.HostID != old.HostID || !w.EndedAt.Equal(*old.EndedAt) || *w.Error != *old.Error {
		t.Fatalf("different outcome on replacement: old %+v, new %+v", old, w)
	}
	out, stderr, code = cli(t, "", "--endpoint", "unix://"+again.Socket, "job", "get", id)
	if code != 0 || strings.Contains(out, "took ") || !strings.Contains(out, "Recorded unknown") {
		t.Fatalf("recovered timing %d %s %s", code, out, stderr)
	}
	_, stderr, code = cli(t, "", "--endpoint", "unix://"+again.Socket, "job", "logs", id)
	if code != 7 || !strings.Contains(stderr, "unavailable after restart") {
		t.Fatalf("logs %d %s", code, stderr)
	}
}

func TestEmptyJobID(t *testing.T) {
	ts, _ := jobServer(t)
	for _, verb := range []string{"wait", "get", "cancel"} {
		_, detail, code := cli(t, "", "--endpoint", "unix:///missing.sock", "--json", "job", verb, "")
		if code != 2 || !strings.Contains(detail, `"field":"job_id"`) {
			t.Errorf("job %s: %d %s", verb, code, detail)
		}
		checkPeerError(t, peerPOST(t, "unix://"+ts.Socket, "job."+verb, `{"job_id":""}`), -32602, "bad_request", "job_id")
	}
}

func TestJobWaitEmptyTimeout(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	for _, args := range [][]string{
		{"job", "wait", "missing", "--timeout="},
		{"api", "call", "job.wait", `{"job_id":"missing","timeout":""}`},
	} {
		out, detail, code := cli(t, "", append([]string{"--endpoint", host, "--json"}, args...)...)
		if code != 2 || out != "" || !strings.Contains(detail, `"field":"timeout"`) {
			t.Errorf("%v: %d %s %s", args, code, out, detail)
		}
	}
}

func TestJobTextEscapesControls(t *testing.T) {
	var out strings.Builder
	cmd := newJobCmd(&globalFlags{})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	g := &globalFlags{}
	s := job.ExampleStart("tools.update")
	s.JobID = "job_\x1b[2J"
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.accepted(cmd, raw); err != nil {
		t.Fatal(err)
	}
	g.jobEnded(cmd, s, "still running")
	s.State = job.Failed
	s.Result = json.RawMessage("{\n\t\"test\":\"\u009b\"}")
	s.Verification = &job.Verification{Instance: "instance\u009d"}
	s.Error = &job.Error{Code: "bad\x1b[2J", Message: "failed\tmessage"}
	if err := g.printJob(&out, s); err != nil {
		t.Fatal(err)
	}
	g.jobEnded(cmd, s, "")
	if strings.ContainsAny(out.String(), "\x1b\t\u009b\u009d") || strings.Contains(out.String(), "atelier -S") || !strings.Contains(out.String(), `bad\x1b[2J`) {
		t.Fatalf("unsafe job output %q", out.String())
	}
}

func TestTerminalErrorsAndLogHints(t *testing.T) {
	ts, _ := jobServer(t)
	host := "unix://" + ts.Socket
	const message = "tool\x1b[31m error\a"
	rpc.Register(ts.Registry(), rpc.Spec{Name: "test.error", Summary: "Fail a read", Safety: rpc.ReadOnly},
		func(context.Context, struct{}) (struct{}, error) {
			return struct{}{}, rpc.NewError(rpc.CodeUnavailable, message)
		})
	_, detail, code := cli(t, "", "--endpoint", host, "api", "call", "test.error")
	if code != 7 || !strings.Contains(detail, `tool\x1b[31m error\x07`) {
		t.Errorf("text error: %d %q", code, detail)
	}
	_, detail, code = cli(t, "", "--endpoint", host, "api", "call", "test.error", "--json")
	var reply peerReply
	oneLine(t, detail, &reply)
	if code != 7 || reply.Error == nil || reply.Error.Message != message {
		t.Errorf("JSON error: %d %q", code, detail)
	}
	_, detail, code = cli(t, "", "--endpoint", host, "job", "logs", "job_\x1b[31m")
	if code != 3 || strings.Contains(detail, "\x1b") || strings.Contains(detail, "atelier -S") {
		t.Errorf("unsafe log error: %d %q", code, detail)
	}
}

func TestLostWaitPreservesJSON(t *testing.T) {
	host := "unix://" + testutil.SocketDir(t) + "/missing\t.sock"
	const id = "job_\x1b[31m"
	_, detail, code := cli(t, "", "--endpoint", host, "job", "wait", id, "--json")
	var reply peerReply
	oneLine(t, detail, &reply)
	if code != 7 || reply.Error == nil || !strings.Contains(reply.Error.Message, host) || !strings.Contains(reply.Error.Message, id) || strings.Contains(reply.Error.Message, "atelier -S") {
		t.Fatalf("lost wait JSON: %d %q", code, detail)
	}
	_, detail, code = cli(t, "", "--endpoint", host, "job", "wait", id)
	if code != 7 || strings.ContainsAny(detail, "\t\x1b") || strings.Contains(detail, "atelier -S") {
		t.Fatalf("lost wait text: %d %q", code, detail)
	}
}

func TestRecoverRejectsLegacySyntaxBeforeLookup(t *testing.T) {
	noLocalServer(t)
	_, detail, code := cli(t, "", "job", "recover", "job_id=job_123")
	if code != 2 || !strings.Contains(detail, "positional") {
		t.Error(code, detail)
	}
	_, detail, code = cli(t, "", "job", "recover", "job_123", "--endpoint", "/tmp/unreachable.sock")
	if code != 2 || !strings.Contains(detail, "original local coordinator") || strings.Contains(detail, "--host") {
		t.Error(code, detail)
	}
}
