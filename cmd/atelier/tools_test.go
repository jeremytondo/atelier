package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestToolsStatusLongVersions(t *testing.T) {
	const rex = "1.0.1+fd6318a2a8b1aeb29f554dc25d55aaaa8febbdb0"
	const core = "0.5.1-dev.265+d31e9a3"
	row := func(name string, version miseapi.Version) miseapi.Row {
		return miseapi.Row{
			Installed: miseapi.Installed{Name: name, Requested: "latest", Current: version},
			Allowed:   version, Latest: version,
		}
	}
	report := miseapi.Report{Tools: []miseapi.Row{
		row("bat", "0.27.0"), row("github:jeremytondo/atelier", core), row("http:rex", rex),
	}}
	ts := startServer(t)
	rpc.Register(ts.Registry(), rpc.Spec{Name: "tools.status", Safety: rpc.ReadOnly, Summary: "fixture"},
		func(context.Context, miseapi.StatusParams) (miseapi.Report, error) { return report, nil })
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	t.Setenv("COLUMNS", "120")
	out, detail, code := cli(t, "", "tools", "status")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || len(lines) != 4 || strings.Contains(out, "NOTE") || strings.Count(out, core) != 3 ||
		strings.Count(out, "1.0.1+fd6318a…") != 3 || strings.Index(lines[0], "CURRENT") != strings.Index(lines[1], "0.27.0") {
		t.Fatalf("exit %d: %s\n%s", code, detail, out)
	}
	for _, width := range []int{120, 80, 48, 24} {
		t.Setenv("COLUMNS", fmt.Sprint(width))
		out, detail, code := cli(t, "", "tools", "status")
		if code != 0 || !strings.Contains(out, "http:rex") || !strings.Contains(out, "0.27.0") {
			t.Fatal(code, detail, out)
		}
		for line := range strings.Lines(out) {
			line = strings.TrimSuffix(line, "\n")
			if utf8.RuneCountInString(line) > width || strings.TrimRight(line, " ") != line || line == "" {
				t.Errorf("bad line at width %d: %q", width, line)
			}
		}
	}
	out, detail, code = cli(t, "", "tools", "status", "--json")
	if code != 0 || strings.Count(out, rex) != 3 {
		t.Fatal(code, detail, out)
	}
}

func TestToolStatusPreservesDistinctBuilds(t *testing.T) {
	const current = "1.0.1+fd6318a2a8b1aeb29f554dc25d55aaaa8febbdb0"
	const next = "1.0.1+fd6318a2a8b1aeb29f554dc25d55aaaa8febbdb1"
	tool := miseapi.Row{
		Installed: miseapi.Installed{Name: "http:rex", Requested: "latest", Current: current},
		Allowed:   next, Latest: next,
	}
	fields := toolStatusFields(tool)
	if fields[1] != current || fields[3] != next || fields[4] != next {
		t.Fatal(fields)
	}
	tool.Note = "first line\nsecond line\tstill a note"
	var out strings.Builder
	showToolStatus(&out, miseapi.Report{Tools: []miseapi.Row{tool}}, 80)
	if !strings.Contains(out.String(), `  NOTE  first line\x0asecond line\x09still a note`) {
		t.Fatal(out.String())
	}
}

// A home owns both the fake program and its state. Refuse any invocation
// outside that home or without the global scope, including readbacks.
func serveTools(t *testing.T, ts *testserver.Server) string {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "mise"), []byte(`#!/bin/sh
set -eu
[ "$1" = --cd ] && [ "$2/.local/bin/mise" = "$0" ] || exit 41
cd "$2"
shift 2
echo "$*" >> calls
case "$*" in
"latest node") echo 24.1 ;;
"ls --global --json")
    if [ -f changed ] && [ -f unreadable ]; then echo "readback failed" >&2; exit 42; fi
    node=20.0; req=20; go=1.26
    if [ -f changed ]; then
        node=20.1

        if [ ! -f partial ]; then go=1.27; fi
    fi
    echo '{"node":[{"version":"'$node'","requested_version":"'$req'","installed":true,"active":true}],"go":[{"version":"'$go'","requested_version":"latest","installed":true,"active":true}],"uv":[{"version":"1","requested_version":"latest","installed":true,"active":true}]}'
    ;;
"outdated --json --global"*)
    if [ -f changed ]; then
        if [ -f partial ]; then echo '{"go":{"current":"1.26","requested":"latest","latest":"1.27"}}'; else echo '{}'; fi
    else
        case "$*" in
        *--bump*) next='"latest":"24.1","bump":"24"' ;;
        *) next='"latest":"20.1"' ;;
        esac
        echo '{"node":{"current":"20.0","requested":"20",'$next'},"go":{"current":"1.26","requested":"latest","latest":"1.27"}}'
    fi
    ;;
"--yes upgrade --global -- go node"|"--yes upgrade --global --bump -- go node")
    case "$*" in *--bump*) touch bump;; esac
    touch changed
    if [ -f partial ]; then echo "go install failed" >&2; exit 9; fi
    ;;
*) echo "unexpected arguments $*" >&2; exit 43 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	miseapi.Register(ts.Server, miseapi.Config{Home: home})
	return home
}

func TestCompiledTools(t *testing.T) {
	local, remote := startServer(t), tailnetServer(t, 1, "me@example.com")
	run := compiledCLI(t, local.Socket)
	t.Setenv("HOME", t.TempDir())
	here, there := serveTools(t, local), serveTools(t, remote)
	for _, tc := range []struct {
		target, home string
		prefix       []string
	}{
		{"unix://" + local.Socket, here, nil},
		{"http://" + remote.Tailnet, there, []string{"--endpoint", "http://" + remote.Tailnet}},
	} {
		post := func(method, params string) json.RawMessage {
			t.Helper()
			r := peerPOST(t, tc.target, method, params)
			if !r.valid() || r.Error != nil {
				t.Fatalf("%s: %+v", method, r.Error)
			}
			return r.Result
		}
		command := func(exit int, args ...string) string {
			t.Helper()
			out, stderr, code := run(t, append(append(tc.prefix, "tools"), args...)...)
			if code != exit || (exit == 0 && stderr != "") {
				t.Fatalf("%v: exit %d stdout %q stderr %q", args, code, out, stderr)
			}
			return out
		}
		reset := func() {
			t.Helper()
			if err := os.Remove(filepath.Join(tc.home, "changed")); err != nil {
				t.Fatal(err)
			}
		}
		params := `{"tools":["node","go"]}`
		status := command(0, "status", "node", "go", "--json")
		row := hostRow(t, status)
		delete(row, "host")
		data, _ := json.Marshal(row)
		testutil.SameJSON(t, "status", data, string(post("tools.status", params)))
		if strings.Contains(status, `"uv"`) || !strings.Contains(status, `"allowed":"20.1"`) || !strings.Contains(status, `"latest":"24.1"`) {
			t.Fatal(status)
		}
		if text := command(0, "status"); !strings.Contains(text, "20.0") || !strings.Contains(text, "uv") || !strings.Contains(text, "ALLOWED") {
			t.Fatal(text)
		}
		var start job.Snapshot
		if err := json.Unmarshal(post("tools.update", params), &start); err != nil || start.JobID == "" {
			t.Fatal("missing job")
		}
		wait := post("job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"5s"}`, start.JobID))
		var direct job.Waited
		if err := json.Unmarshal(wait, &direct); err != nil {
			t.Fatal(err)
		}
		if direct.State != job.Succeeded || !direct.Done {
			t.Fatalf("rpc wait %s", wait)
		}
		reset()
		var cli job.Waited
		oneLine(t, command(0, "update", "node", "go", "--json"), &cli)
		if cli.State != job.Succeeded || !cli.Done || cli.Kind != "tools.update" {
			t.Fatalf("cli wait %+v", cli)
		}
		testutil.SameJSON(t, "update", cli.Result, string(direct.Result))
		if strings.Contains(string(cli.Result), `"to":"24.2"`) || strings.Contains(string(cli.Result), `"requested_after":"24"`) || strings.Contains(string(cli.Result), `"uv"`) {
			t.Fatalf("upgrade %s", cli.Result)
		}
		text := command(0, "update")
		if !strings.Contains(text, "Nothing to upgrade") || !strings.Contains(text, "unchanged at") {
			t.Fatalf("no-op %s", text)
		}
		calls, err := os.ReadFile(filepath.Join(tc.home, "calls"))
		if err != nil || strings.Count(string(calls), "--yes upgrade") != 2 {
			t.Fatalf("calls %s %v", calls, err)
		}
	}
	// Exercise failure output in both modes against the same fixture.
	for _, problem := range []string{"partial", "unreadable"} {
		marker := filepath.Join(there, problem)
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			t.Fatal(err)
		}
		for _, jsonMode := range []bool{true, false} {
			if err := os.Remove(filepath.Join(there, "changed")); err != nil {
				t.Fatal(err)
			}
			args := []string{"--endpoint", "http://" + remote.Tailnet, "tools", "update"}
			if jsonMode {
				args = append(args, "--json")
			}
			out, stderr, exit := run(t, args...)
			if exit != 8 || (jsonMode && stderr != "") {
				t.Fatalf("exit %d %s %s", exit, out, stderr)
			}
			if jsonMode {
				var w job.Waited
				oneLine(t, out, &w)
				var result miseapi.Result
				if json.Unmarshal(w.Result, &result) != nil || w.State != job.Failed || !w.Done || w.Error == nil {
					t.Fatalf("job %s", out)
				}
				if problem == "partial" {
					if !strings.Contains(w.Error.Message, "go install failed") || len(result.Upgraded) != 1 || result.Upgraded[0].To != "20.1" || len(result.Unchanged) != 2 || result.Outdated == nil || len(*result.Outdated) != 1 {
						t.Fatalf("partial %s", out)
					}
				} else if result.Outdated != nil || len(result.Unverified) != 3 || !strings.Contains(result.VerificationError, "readback failed") {
					t.Fatalf("unknown %s", out)
				}
			} else if problem == "partial" {
				if !strings.Contains(out, "20.0 → 20.1") || !strings.Contains(out, "still outdated") || !strings.Contains(stderr, "go install failed") {
					t.Fatalf("partial %q %q", out, stderr)
				}
			} else if !strings.Contains(out, "unknown") || !strings.Contains(stderr, "verification failed") || strings.Contains(out, "Nothing to upgrade") {
				t.Fatalf("unknown %q %q", out, stderr)
			}
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}
	if calls, err := os.ReadFile(filepath.Join(here, "calls")); err != nil || strings.Count(string(calls), "--yes upgrade") != 2 {
		t.Fatalf("unexpected local calls %s %v", calls, err)
	}
}

func TestToolsRejectMixedSelection(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	t.Setenv("HOME", t.TempDir())
	home := serveTools(t, ts)
	peer := "http://" + ts.Tailnet
	for _, missing := range []string{"ggo", "node@24"} {
		params := fmt.Sprintf(`{"tools":["node","go",%q]}`, missing)
		args := []string{"node", "go", missing, "--json"}
		status := peerPOST(t, peer, "tools.status", params)
		out, stderr, exit := run(t, append([]string{"--endpoint", peer, "tools", "status"}, args...)...)
		var cli peerReply
		if err := json.Unmarshal(hostRow(t, out)["error"], &cli.Error); err != nil {
			t.Fatal(err)
		}
		if !status.valid() || status.Error == nil || status.Error.Data.Code != "not_found" || status.Error.Data.Field != "tools" ||
			exit != 3 || stderr != "" || cli.Error == nil || *cli.Error != *status.Error || !strings.Contains(status.Error.Message, missing) {
			t.Fatalf("status for %s: RPC %+v CLI %d %q %q", missing, status.Error, exit, out, stderr)
		}

		start := peerPOST(t, peer, "tools.update", params)
		var jobStart job.Snapshot
		if json.Unmarshal(start.Result, &jobStart) != nil || jobStart.JobID == "" {
			t.Fatalf("start %+v", start)
		}
		wait := peerPOST(t, peer, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"5s"}`, jobStart.JobID))
		out, stderr, exit = run(t, append([]string{"--endpoint", peer, "tools", "update"}, args...)...)
		var direct, compiled job.Waited
		oneLine(t, out, &compiled)
		if json.Unmarshal(wait.Result, &direct) != nil || exit != 8 || stderr != "" {
			t.Fatalf("RPC wait %s CLI %d %q %q", wait.Result, exit, out, stderr)
		}
		for _, w := range []job.Waited{direct, compiled} {
			if !w.Done || w.State != job.Failed || w.Result != nil || w.Error == nil || w.Error.Code != "not_found" || w.Error.Field != "tools" || w.Error.Message != status.Error.Message {
				t.Fatalf("upgrade for %s: %+v error %+v", missing, w, w.Error)
			}
		}
	}
	if calls, err := os.ReadFile(filepath.Join(home, "calls")); err != nil || string(calls) != strings.Repeat("ls --global --json\n", 8) {
		t.Fatalf("want inventory reads only, got %s %v", calls, err)
	}
}

func TestToolsPreflightAndLostReplies(t *testing.T) {
	local := startServer(t)
	run := compiledCLI(t, local.Socket)
	t.Setenv("HOME", t.TempDir())
	miseapi.Register(local.Server, miseapi.Config{Home: t.TempDir(), Find: func() (string, error) { return "", os.ErrNotExist }})
	for _, verb := range []string{"update", "status"} {
		out, stderr, code := run(t, "tools", verb, "--json")
		if code != 4 || !strings.Contains(out+stderr, "mise") {
			t.Fatalf("missing mise %d %q %q", code, out, stderr)
		}
	}
	ts := tailnetServer(t, 1, "me@example.com")
	home := serveTools(t, ts)
	target := "http://" + ts.Tailnet
	def := peerPOST(t, target, "help.method", `{"method":"tools.update"}`).Result
	status := peerPOST(t, target, "server.status", "{}").Result
	for _, tc := range []string{"bad input", "old revision", "legacy", "missing", "lost start", "lost wait", "inconsistent wait", "wrong kind"} {
		t.Run(tc, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(def, &doc); err != nil {
				t.Fatal(err)
			}
			props := doc["result"].(map[string]any)["properties"].(map[string]any)
			switch tc {
			case "legacy":
				props["result"] = map[string]any{}
			case "missing":
				delete(props, "result")
			}
			method, _ := json.Marshal(doc)
			var actions, requests, waits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var q struct {
					Method     string
					ID, Params json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
					return
				}
				var result json.RawMessage
				switch q.Method {
				case "help.method":
					result = method
				case "server.status":
					result = status
					if tc == "old revision" {
						result = []byte(`{"api_revision":5,"api_min_revision":5}`)
					}
				case "tools.update":
					actions.Add(1)
					if string(q.Params) != `{"tools":["node","go"]}` {
						t.Errorf("params %s", q.Params)
					}
					if tc == "lost start" {
						panic(http.ErrAbortHandler)
					}
					var st struct {
						HostID string `json:"host_id"`
					}
					json.Unmarshal(status, &st)
					result = []byte(fmt.Sprintf(`{"kind":"tools.update","state":"running","job_id":"job_test","host_id":%q}`, st.HostID))
				case "job.wait":
					switch tc {
					case "lost wait":
						if waits.Add(1) == 1 {
							panic(http.ErrAbortHandler)
						}
						var st struct {
							HostID string `json:"host_id"`
						}
						json.Unmarshal(status, &st)
						result = []byte(fmt.Sprintf(`{"job_id":"job_test","host_id":%q,"kind":"tools.update","state":"succeeded","done":true,"result":{"attempted":true,"upgraded":[],"unchanged":[],"unverified":[],"outdated":[]}}`, st.HostID))
					case "inconsistent wait":
						result = []byte(`{"job_id":"job_test","kind":"tools.update","state":"running","done":true}`)
					case "wrong kind":
						result = []byte(`{"job_id":"job_test","kind":"service.restart","state":"running","done":false}`)
					default:
						panic(http.ErrAbortHandler)
					}
				default:
					t.Errorf("unexpected %s", q.Method)
				}
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, q.ID, result)
			}))
			defer server.Close()
			fail := func(exit int, hint string, args ...string) {
				t.Helper()
				out, stderr, got := run(t, append([]string{"--json", "--endpoint", server.URL, "tools", "update"}, args...)...)
				var reply peerReply
				oneLine(t, stderr, &reply)
				if got != exit || out != "" || reply.Error == nil || !strings.Contains(reply.Error.Message, hint) {
					t.Fatalf("%v exit %d %q %q", args, got, out, stderr)
				}
			}
			args := []string{"node", "go"}
			var want int32
			switch tc {
			case "bad input":
				for _, input := range []string{"tools=", "tools=--bump", "tools=node", "bump=1", "bump=true bump=true", "--bump"} {
					fail(2, "", strings.Fields(input)...)
				}
				if requests.Load() != 0 {
					t.Errorf("bad input contacted server")
				}
			case "old revision":
				fail(4, "compatible API revisions", args...)
				if requests.Load() != 1 {
					t.Error("continued past incompatible revision")
				}
			case "lost start":
				want = 1
				fail(7, "may have", args...)
			case "lost wait":
				want = 1
				out, stderr, code := run(t, append([]string{"--json", "--endpoint", server.URL, "tools", "update"}, args...)...)
				if code != 0 || waits.Load() != 2 || !strings.Contains(out, "job_test") {
					t.Fatalf("reconnect %d %s %s", code, out, stderr)
				}
			case "inconsistent wait", "wrong kind":
				want = 1
				fail(7, "job_test", args...)
			default:
				fail(4, "schema", args...)
			}
			if actions.Load() != want {
				t.Errorf("%d dispatches, wanted %d", actions.Load(), want)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(home, "calls")); !os.IsNotExist(err) {
		t.Fatalf("unexpected mise invocation %v", err)
	}
}

// Hold each inventory read until the competing CLI request returns.
type pausedUpgrade struct {
	reading chan chan struct{}
	changes atomic.Int32
}

func (p *pausedUpgrade) Output(ctx context.Context, _ string, args ...string) (string, error) {
	if slices.Contains(args, "ls") {
		resume := make(chan struct{})
		select {
		case p.reading <- resume:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		select {
		case <-resume:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		version := 1 + p.changes.Load()
		return fmt.Sprintf(`{"node":[{"requested_version":"latest","version":"%d","installed":true,"active":true}]}`, version), nil
	}
	if p.changes.Load() == 0 {
		return `{"node":{"requested":"latest","current":"1","latest":"2"}}`, nil
	}
	return "{}", nil
}

func (p *pausedUpgrade) Run(_ context.Context, _ string, _ ...string) error {
	p.changes.Add(1)
	return nil
}

func TestToolsExclusiveThroughReadback(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	p := &pausedUpgrade{reading: make(chan chan struct{})}
	miseapi.Register(ts.Server, miseapi.Config{
		Home: t.TempDir(), Find: func() (string, error) { return "/fake/mise", nil },
		Runner: func(*job.Job) command.Runner { return p },
	})
	peer := "http://" + ts.Tailnet
	reply := peerPOST(t, peer, "tools.update", `{"tools":["node"]}`)
	var start job.Snapshot
	if json.Unmarshal(reply.Result, &start) != nil || start.JobID == "" {
		t.Fatalf("start %+v", reply)
	}
	for i := range 2 {
		select {
		case resume := <-p.reading:
			out, stderr, code := run(t, "--endpoint", peer, "tools", "update", "go", "--json")
			close(resume)
			if code != 7 || out != "" || !strings.Contains(stderr, start.JobID) {
				t.Fatalf("read %d, competing upgrade %d %q %q", i, code, out, stderr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("missing inventory read %d", i)
		}
	}
	reply = peerPOST(t, peer, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"2s"}`, start.JobID))
	var end job.Waited
	if json.Unmarshal(reply.Result, &end) != nil || !end.Done || end.State != job.Succeeded || p.changes.Load() != 1 {
		t.Fatalf("changes %d, wait %s", p.changes.Load(), reply.Result)
	}
}

func TestBumpMigration(t *testing.T) {
	_, detail, code := cli(t, "", "tools", "update", "--bump")
	if code != 2 || !strings.Contains(detail, "global mise request") {
		t.Fatal(code, detail)
	}
}
