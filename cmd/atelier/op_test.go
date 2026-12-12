package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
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

// opServer runs a test server with test.steps, a mock multi-step op method
// that exists only in tests. Its job sends the op's ID on the returned
// channel when its ctx is canceled.
func opServer(t *testing.T) (*testserver.Server, <-chan string) {
	t.Helper()
	ts := startServer(t)
	stopped := make(chan string, 16)
	rpc.Register(ts.Registry(), rpc.Spec{Name: "test.steps", Summary: "Run a mock multi-step op.", Safety: rpc.Mutating},
		func(_ context.Context, p stepsParams) (op.Snapshot, error) {
			delay := time.Duration(p.DelayMS) * time.Millisecond
			return ts.Ops().Start("test.steps", func(ctx context.Context, o *op.Op) (any, error) {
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
					o.Log(op.Stdout, fmt.Sprintf("step %d", i))
					o.Progress(fmt.Sprintf("step %d of %d", i, p.Steps), new(float64(i*100/p.Steps)))
					if p.Fail && i == 2 {
						o.Log(op.Stderr, "something broke")
						return nil, rpc.NewError(rpc.CodeRefused, "step 2 broke")
					}
				}
				for i := 1; p.Block; i++ {
					if !pause() {
						return nil, ctx.Err()
					}
					o.Log(op.Stdout, fmt.Sprintf("tick %d", i))
				}
				return map[string]int{"steps": p.Steps}, nil
			})
		})
	return ts, stopped
}

// startOp starts a test.steps op through the CLI and returns its ID.
func startOp(t *testing.T, ts *testserver.Server, p stepsParams) string {
	t.Helper()
	params, _ := json.Marshal(p)
	stdout, stderr, code := cli(t, "", "-H", "unix://"+ts.Socket, "api", "call", "test.steps", string(params))
	if code != 0 {
		t.Fatalf("starting test.steps: exit %d: %s", code, stderr)
	}
	var s op.Snapshot
	oneLine(t, stdout, &s)
	if s.State != op.Running || s.OpID == "" || s.Kind != "test.steps" {
		t.Fatalf("test.steps returned %s", stdout)
	}
	return s.OpID
}

func TestOpWaitSucceeds(t *testing.T) {
	ts, _ := opServer(t)
	host := "unix://" + ts.Socket
	id := startOp(t, ts, stepsParams{Steps: 3, DelayMS: 20})
	stdout, stderr, code := cli(t, "", "-H", host, "op", "wait", id, "--for", "10s", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var w op.Waited
	oneLine(t, stdout, &w)
	if !w.Done || w.OpID != id || w.State != op.Succeeded || string(w.Result) != `{"steps":3}` || w.LogLines != 3 || w.EndedAt == nil || w.Progress == nil || *w.Progress.Percent != 100 {
		t.Errorf("op wait = %s", stdout)
	}

	// The wait may take longer than --timeout, which only bounds what comes
	// on top of --for.
	id = startOp(t, ts, stepsParams{Steps: 4, DelayMS: 150})
	start := time.Now()
	stdout, stderr, code = cli(t, "", "-H", host, "--timeout", "200ms", "op", "wait", id, "--for", "10s", "--json")
	if code != 0 {
		t.Fatalf("waiting longer than --timeout: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &w)
	if !w.Done || w.State != op.Succeeded || time.Since(start) < 400*time.Millisecond {
		t.Errorf("op wait = %s after %v", stdout, time.Since(start))
	}
}

func TestOpWaitTimeoutAndCancel(t *testing.T) {
	ts, stopped := opServer(t)
	host := "unix://" + ts.Socket
	id := startOp(t, ts, stepsParams{Steps: 1, DelayMS: 10, Block: true})

	// --for passes: exit 10, with the running op on stdout.
	start := time.Now()
	stdout, stderr, code := cli(t, "", "-H", host, "op", "wait", id, "--for", "100ms", "--json")
	if code != 10 || stderr != "" {
		t.Fatalf("exit %d, stderr %q; want 10 and nothing", code, stderr)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("--for 100ms waited %v", elapsed)
	}
	var w op.Waited
	oneLine(t, stdout, &w)
	if w.Done || w.State != op.Running || w.OpID != id || w.EndedAt != nil {
		t.Errorf("op wait timing out = %s", stdout)
	}
	if !strings.Contains(stdout, `"done":false`) {
		t.Errorf("op wait doesn't say done false: %s", stdout)
	}
	_, stderr, code = cli(t, "", "-H", host, "op", "wait", id, "--for", "0s")
	if code != 10 || stderr != "atelier: op "+id+" is still running after --for 0s\n" {
		t.Errorf("--for 0s without --json: exit %d, stderr %q", code, stderr)
	}

	// op cancel stops the job.
	stdout, stderr, code = cli(t, "", "-H", host, "op", "cancel", id, "--json")
	if code != 0 {
		t.Fatalf("op cancel: exit %d: %s", code, stderr)
	}
	var s op.Snapshot
	oneLine(t, stdout, &s)
	if s.State != op.Canceled || !s.CancelRequested || s.Error != nil {
		t.Errorf("op cancel = %s", stdout)
	}
	select {
	case got := <-stopped:
		if got != id {
			t.Errorf("stopped %s, want %s", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job's ctx wasn't canceled")
	}
	stdout, stderr, code = cli(t, "", "-H", host, "op", "wait", id, "--json")
	if code != 9 || stderr != "" {
		t.Errorf("waiting for a canceled op: exit %d, stderr %q", code, stderr)
	}
	oneLine(t, stdout, &w)
	if !w.Done || w.State != op.Canceled {
		t.Errorf("op wait = %s", stdout)
	}
	// Canceling again changes nothing.
	stdout, _, code = cli(t, "", "-H", host, "op", "cancel", id)
	if code != 0 || !strings.Contains(stdout, "State      canceled\n") {
		t.Errorf("canceling again: exit %d:\n%s", code, stdout)
	}
}

func TestOpWaitFails(t *testing.T) {
	ts, _ := opServer(t)
	host := "unix://" + ts.Socket
	id := startOp(t, ts, stepsParams{Steps: 3, DelayMS: 10, Fail: true})
	stdout, stderr, code := cli(t, "", "-H", host, "op", "wait", id, "--for", "10s", "--json")
	if code != 8 || stderr != "" {
		t.Fatalf("exit %d, stderr %q; want 8", code, stderr)
	}
	var w op.Waited
	oneLine(t, stdout, &w)
	if !w.Done || w.State != op.Failed || w.Error == nil || w.Error.Code != rpc.CodeRefused || w.Error.Message != "step 2 broke" || w.Result != nil {
		t.Errorf("op wait = %s", stdout)
	}
	_, stderr, code = cli(t, "", "-H", host, "op", "wait", id)
	if code != 8 || stderr != "atelier: op "+id+" failed: refused: step 2 broke\n" {
		t.Errorf("without --json: exit %d, stderr %q", code, stderr)
	}
}

func TestOpWaitConnectTimeout(t *testing.T) {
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
	// Connecting gets --timeout, not --for on top of it.
	start := time.Now()
	stdout, stderr, code := cli(t, "", "-H", "https://"+ln.Addr().String(), "--timeout", "200ms", "op", "wait", "op_x", "--for", "1m")
	if code != 6 || stdout != "" || !strings.Contains(stderr, "didn't answer in time") {
		t.Errorf("exit %d, stdout %q, stderr %q; want 6, a timeout", code, stdout, stderr)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("connecting took %v", elapsed)
	}
}

func TestOpErrors(t *testing.T) {
	ts, _ := opServer(t)
	host := "unix://" + ts.Socket
	for name, tt := range map[string]struct {
		args []string
		code int
		want string
	}{
		"wait unknown":   {[]string{"op", "wait", "op_nope"}, 3, "not_found"},
		"get unknown":    {[]string{"op", "get", "op_nope"}, 3, "not_found"},
		"logs unknown":   {[]string{"op", "logs", "op_nope"}, 3, "not_found"},
		"follow unknown": {[]string{"op", "logs", "-f", "op_nope"}, 3, "not_found"},
		"cancel unknown": {[]string{"op", "cancel", "op_nope"}, 3, "not_found"},
		"empty state":    {[]string{"op", "list", "--state="}, 2, "bad_request"},
		"bad state":      {[]string{"op", "list", "--state", "done"}, 2, "bad_request"},
		"negative --for": {[]string{"op", "wait", "op_x", "--for", "-1s"}, 2, "--for -1s must be from 0 to 24h"},
		"--for too long": {[]string{"op", "wait", "op_x", "--for", "25h"}, 2, "--for 25h0m0s must be from 0 to 24h"},
		"no op ID":       {[]string{"op", "wait"}, 2, "bad_request"},
		"unknown sub":    {[]string{"op", "nope"}, 2, "unknown command"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := cli(t, "", append([]string{"-H", host}, tt.args...)...)
			if code != tt.code || stdout != "" || !strings.Contains(stderr, tt.want) {
				t.Errorf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, tt.code, tt.want)
			}
		})
	}
}

func TestOpGetListLogs(t *testing.T) {
	ts, _ := opServer(t)
	host := "unix://" + ts.Socket
	id := startOp(t, ts, stepsParams{Steps: 3})
	if _, _, code := cli(t, "", "-H", host, "op", "wait", id, "--json"); code != 0 {
		t.Fatalf("op wait: exit %d", code)
	}

	stdout, stderr, code := cli(t, "", "-H", host, "op", "get", id, "--json")
	if code != 0 {
		t.Fatalf("op get: exit %d: %s", code, stderr)
	}
	var s op.Snapshot
	oneLine(t, stdout, &s)
	if s.State != op.Succeeded || s.Logs != nil {
		t.Errorf("op get = %s", stdout)
	}
	stdout, _, code = cli(t, "", "-H", host, "op", "get", id, "--logs")
	for _, want := range []string{"Op ID      " + id + "\n", "State      succeeded\n", "Progress   step 3 of 3 (100%)\n", `Result     {"steps":3}` + "\n", "\nstep 1\nstep 2\nstep 3\n"} {
		if code != 0 || !strings.Contains(stdout, want) {
			t.Errorf("op get --logs doesn't say %q:\n%s", want, stdout)
		}
	}

	stdout, _, code = cli(t, "", "-H", host, "op", "list", "--state", "succeeded", "--json")
	var list op.List
	oneLine(t, stdout, &list)
	if code != 0 || len(list.Ops) != 1 || list.Ops[0].OpID != id {
		t.Errorf("op list --json = %s", stdout)
	}
	stdout, _, _ = cli(t, "", "-H", host, "op", "list", "--state", "running")
	if stdout != "OP_ID  KIND  STATE  STARTED\n" {
		t.Errorf("op list --state running:\n%s", stdout)
	}
	stdout, _, _ = cli(t, "", "-H", host, "op", "list")
	if !strings.Contains(stdout, id+"  test.steps  succeeded  ") {
		t.Errorf("op list:\n%s", stdout)
	}

	stdout, _, code = cli(t, "", "-H", host, "op", "logs", id)
	if code != 0 || stdout != "step 1\nstep 2\nstep 3\n" {
		t.Errorf("op logs: exit %d:\n%s", code, stdout)
	}
	stdout, _, code = cli(t, "", "-H", host, "op", "logs", id, "--json")
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if code != 0 || len(lines) != 3 {
		t.Fatalf("op logs --json: exit %d:\n%s", code, stdout)
	}
	var l op.LogLine
	if err := json.Unmarshal([]byte(lines[2]), &l); err != nil || l.LineNo != 3 || l.Stream != op.Stdout || l.Line != "step 3" || l.Time.IsZero() {
		t.Errorf("op logs --json line = %s", lines[2])
	}
}

func TestOpLogsFollow(t *testing.T) {
	ts, _ := opServer(t)
	host := "unix://" + ts.Socket

	// Following from the start, while the op runs: each line once, in order.
	id := startOp(t, ts, stepsParams{Steps: 6, DelayMS: 30})
	stdout, stderr, code := cli(t, "", "-H", host, "op", "logs", id, "-f", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("op logs -f: exit %d: %s", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("op logs -f printed %d lines:\n%s", len(lines), stdout)
	}
	for i, line := range lines {
		var l op.LogLine
		if err := json.Unmarshal([]byte(line), &l); err != nil || l.LineNo != i+1 || l.Line != fmt.Sprintf("step %d", i+1) {
			t.Errorf("line %d = %s", i+1, line)
		}
	}

	// Following a failed op exits as op wait would.
	id = startOp(t, ts, stepsParams{Steps: 3, DelayMS: 20, Fail: true})
	stdout, stderr, code = cli(t, "", "-H", host, "op", "logs", id, "-f")
	if code != 8 || stdout != "step 1\nstep 2\nsomething broke\n" || stderr != "atelier: op "+id+" failed: refused: step 2 broke\n" {
		t.Errorf("following a failing op: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	// Following an op that has ended prints its log and exits at once.
	stdout, _, code = cli(t, "", "-H", host, "op", "logs", id, "-f", "--json")
	if code != 8 || strings.Count(stdout, "\n") != 3 {
		t.Errorf("following an ended op: exit %d:\n%s", code, stdout)
	}
}

// TestOpEventsNDJSON streams a running op's events with atelier events, as
// NDJSON, then cancels it and sees its done event.
func TestOpEventsNDJSON(t *testing.T) {
	ts, _ := opServer(t)
	host := "unix://" + ts.Socket
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	var stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"events", "-H", host, "--topic", "op.*", "--json"}, strings.NewReader(""), pw, &stderr)
		pw.Close()
	}()
	// The op ticks until canceled, so its events reach the stream whenever
	// the subscription starts.
	id := startOp(t, ts, stepsParams{DelayMS: 20, Block: true})

	lines := bufio.NewScanner(pr)
	next := func() (rpc.Event, op.Event) {
		t.Helper()
		if !lines.Scan() {
			t.Fatalf("stream ended early: %v; stderr: %s", lines.Err(), stderr.String())
		}
		var ev rpc.Event
		if err := json.Unmarshal(lines.Bytes(), &ev); err != nil {
			t.Fatalf("line %q isn't JSON: %v", lines.Text(), err)
		}
		var data op.Event
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("event data %s: %v", ev.Data, err)
		}
		if ev.Topic != data.Topic() || data.OpID != id {
			t.Fatalf("event %s", lines.Text())
		}
		return ev, data
	}
	var lineNo int
	var seq uint64
	for i := range 3 {
		ev, data := next()
		if data.Kind != op.EventLog || data.Stream != op.Stdout || data.Line != fmt.Sprintf("tick %d", data.LineNo) {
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

	if _, stderr, code := cli(t, "", "-H", host, "op", "cancel", id); code != 0 {
		t.Fatalf("op cancel: exit %d: %s", code, stderr)
	}
	for {
		_, data := next()
		if data.Kind == op.EventLog {
			continue
		}
		if data.Kind != op.EventDone || data.State != op.Canceled || data.Error != nil || data.Result != nil {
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
	lines := []op.LogLine{{LineNo: 1, Line: "\x1b]0;pwned\x07\x1b[31mred\tok\r\u009b2J ✓"}}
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
