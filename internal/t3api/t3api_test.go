package t3api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/t3api"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

const (
	webapp   = "0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3"
	dotfiles = "5a4b3c2d-1e0f-4a9b-8c7d-6e5f4a3b2c1d"
)

// fakeT3 is a T3 Code server, read from fixtures in testdata, whose
// t3_thread_list filters and pages as T3's does. It never touches T3.
type fakeT3 struct {
	// down, when set, is every call's error, as when T3 is missing or
	// stopped.
	down error
	// openErr, when set, is Open's error, as for a missing token.
	openErr error
	// callErr, when set, is a tool call's error.
	callErr func(tool string) error

	projects []t3.Project
	threads  []t3.Thread

	mu     sync.Mutex
	calls  []string
	opened int
	closed int
}

func load(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}

func live(t *testing.T) *fakeT3 {
	f := &fakeT3{}
	load(t, "t3_project_list.json", &f.projects)
	load(t, "t3_thread_list.json", &f.threads)
	return f
}

func (f *fakeT3) setDown(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = err
}

func (f *fakeT3) Environment(context.Context) (t3.Runtime, t3.Environment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "environment")
	if f.down != nil {
		return t3.Runtime{}, t3.Environment{}, f.down
	}
	rt := t3.Runtime{PID: 4242, Origin: "http://127.0.0.1:3773", StartedAt: time.Date(2026, 12, 2, 16, 20, 0, 0, time.UTC), ServerVersion: "0.1.14", ServiceManaged: true}
	var env t3.Environment
	json.Unmarshal([]byte(`{"environmentId":"2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a","label":"ws1","platform":{"os":"linux","arch":"x64"},"serverVersion":"0.1.14"}`), &env)
	return rt, env, nil
}

func (f *fakeT3) Open(context.Context) (t3api.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "open")
	if f.down != nil {
		return nil, f.down
	}
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.opened++
	return session{f}, nil
}

type session struct{ f *fakeT3 }

func (s session) Close(context.Context) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.closed++
}

func (s session) Call(_ context.Context, tool string, args, result any) error {
	f := s.f
	b, _ := json.Marshal(args)
	f.mu.Lock()
	f.calls = append(f.calls, tool+" "+string(b))
	down, callErr := f.down, f.callErr
	f.mu.Unlock()
	if down != nil {
		return down
	}
	if callErr != nil {
		if err := callErr(tool); err != nil {
			return err
		}
	}
	var res any
	switch tool {
	case t3.ToolProjectList:
		var a t3.ProjectListArgs
		json.Unmarshal(b, &a)
		page, next := pageOf(f.projects, a.Cursor, a.Limit)
		res = t3.ProjectList{Projects: page, NextCursor: next}
	case t3.ToolThreadList:
		var a t3.ThreadListArgs
		json.Unmarshal(b, &a)
		if a.ProjectID == "" && !a.AllProjects {
			return &t3.ToolError{Tool: tool, Message: "Give projectId outside a thread."}
		}
		var match []t3.Thread
		for _, th := range f.threads {
			if (a.AllProjects || th.ProjectID == a.ProjectID) && (a.Statuses == nil || slices.Contains(a.Statuses, th.Status)) {
				match = append(match, th)
			}
		}
		page, next := pageOf(match, a.Cursor, a.Limit)
		res = t3.ThreadList{Threads: page, NextCursor: next, Total: len(match)}
	default:
		return &t3.ToolError{Tool: tool, Message: "no such tool"}
	}
	data, _ := json.Marshal(res)
	return json.Unmarshal(data, result)
}

func pageOf[T any](all []T, cursor, limit int) ([]T, *int) {
	if limit == 0 {
		limit = t3.MaxPage
	}
	end := min(cursor+limit, len(all))
	if cursor >= len(all) {
		return []T{}, nil
	}
	if end < len(all) {
		return all[cursor:end], &end
	}
	return all[cursor:end], nil
}

func (f *fakeT3) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func start(t *testing.T, fake *fakeT3) *client.Client {
	t.Helper()
	ts := testserver.Start(t)
	t3api.Register(ts.Server, t3api.Config{Client: fake, TokenFile: "/home/me/.local/state/atelier/t3-token"})
	target, err := client.Resolve(context.Background(), "unix://"+ts.Socket)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	t.Cleanup(c.Close)
	return c
}

func call(t *testing.T, c *client.Client, method, params string) (json.RawMessage, *rpc.Error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.Call(ctx, method, json.RawMessage(params))
	if err != nil {
		var e *rpc.Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: %v", method, err)
		}
		return nil, e
	}
	return res, nil
}

func sameJSON(t *testing.T, what string, got json.RawMessage, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: %v in %s", what, err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want: %v", err)
	}
	if diff := cmp.Diff(w, g); diff != "" {
		t.Errorf("%s (-want +got):\n%s\ngot %s", what, diff, got)
	}
}

func TestCapabilityGating(t *testing.T) {
	for name, down := range map[string]error{
		"not installed": t3.ErrNotInstalled,
		"not running":   t3.ErrNotRunning,
		"answering":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			fake := live(t)
			fake.down = down
			c := start(t, fake)

			res, e := call(t, c, "server.status", "")
			if e != nil {
				t.Fatal(e)
			}
			var status struct{ Capabilities []string }
			json.Unmarshal(res, &status)
			if got := slices.Contains(status.Capabilities, "t3"); got != (down == nil) {
				t.Errorf("capabilities %v, want t3 listed: %v", status.Capabilities, down == nil)
			}
			for _, m := range []string{"t3.status", "t3.projects", "t3.threads"} {
				res, e := call(t, c, m, "{}")
				if down != nil {
					if e == nil || e.Data.Code != rpc.CodeNotSupported {
						t.Errorf("%s without T3 = %s, %v; want not_supported", m, res, e)
					}
					continue
				}
				if e != nil {
					t.Errorf("%s with T3 = %v", m, e)
				}
			}
			if down != nil {
				// Only the probe touched T3, once: its answer is kept.
				if got := fake.Calls(); !slices.Equal(got, []string{"environment"}) {
					t.Errorf("T3 was called %q, want only the probe", got)
				}
			}
		})
	}
}

func TestStatus(t *testing.T) {
	fake := live(t)
	c := start(t, fake)
	res, e := call(t, c, "t3.status", "")
	if e != nil {
		t.Fatal(e)
	}
	sameJSON(t, "t3.status", res, `{"version":"0.1.14","environment_id":"2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a","label":"ws1","platform":"linux_x64",
		"url":"http://127.0.0.1:3773","pid":4242,"started_at":"2026-12-02T16:20:00Z","service_managed":true,
		"listing":"ok","projects":2,"threads":{"total":4,"active":2}}`)
	if fake.opened != 1 || fake.closed != 1 {
		t.Errorf("opened %d sessions and closed %d, want one", fake.opened, fake.closed)
	}
}

// TestStatusWithoutToken reports the server, without counts, when the
// token is missing, unsafe or refused, whenever T3 says so.
func TestStatusWithoutToken(t *testing.T) {
	for _, tc := range []struct {
		name, listing string
		open, call    error
	}{
		{"missing", "no_token", fmt.Errorf("%w: /home/me/.local/state/atelier/t3-token doesn't exist", t3.ErrNoToken), nil},
		{"unsafe", "token_unsafe", fmt.Errorf("%w: it can be read by others; chmod 600 it", t3.ErrTokenUnsafe), nil},
		{"refused", "token_refused", t3.ErrUnauthorized, nil},
		{"revoked midway", "token_refused", nil, t3.ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := live(t)
			fake.openErr = tc.open
			if tc.call != nil {
				fake.callErr = func(tool string) error {
					if tool == t3.ToolThreadList {
						return tc.call
					}
					return nil
				}
			}
			c := start(t, fake)
			res, e := call(t, c, "t3.status", "")
			if e != nil {
				t.Fatal(e)
			}
			var m map[string]any
			json.Unmarshal(res, &m)
			if m["listing"] != tc.listing || m["projects"] != nil || m["threads"] != nil || m["version"] != "0.1.14" {
				t.Errorf("t3.status = %s, want listing %s without counts", res, tc.listing)
			}
			if msg, _ := m["listing_error"].(string); !strings.Contains(msg, "t3 auth session issue") && tc.listing != "token_unsafe" {
				t.Errorf("listing_error %q doesn't say how to issue a token", msg)
			}
		})
	}
}

const wantProjects = `{"projects":[
	{"id":"0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3","name":"webapp","path":"/home/me/Projects/webapp","threads":3,"active_threads":2,"updated_at":"2026-12-03T09:41:07Z"},
	{"id":"5a4b3c2d-1e0f-4a9b-8c7d-6e5f4a3b2c1d","name":"dotfiles","path":"/home/me/dotfiles","archived":true,"threads":1,"active_threads":0,"updated_at":"2026-12-02T16:20:00Z"}]}`

func TestProjects(t *testing.T) {
	fake := live(t)
	c := start(t, fake)
	res, e := call(t, c, "t3.projects", "")
	if e != nil {
		t.Fatal(e)
	}
	sameJSON(t, "t3.projects", res, wantProjects)
}

// TestProjectsPaged pages through more projects than one page holds.
func TestProjectsPaged(t *testing.T) {
	fake := live(t)
	for i := range 150 {
		fake.projects = append(fake.projects, t3.Project{ID: fmt.Sprintf("p%03d", i), Title: fmt.Sprint("p", i), WorkspaceRoot: fmt.Sprint("/p/", i)})
	}
	c := start(t, fake)
	res, e := call(t, c, "t3.projects", "")
	if e != nil {
		t.Fatal(e)
	}
	var got t3api.Projects
	json.Unmarshal(res, &got)
	if len(got.Projects) != 152 || got.Projects[151].ID != "p149" {
		t.Errorf("t3.projects listed %d projects, want 152 in order", len(got.Projects))
	}
}

const (
	running  = `{"id":"6f1c2a4e-8d3b-4f7a-9c21-0b5e7d9a3f10","title":"Add a dark theme","project_id":"0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3","project":"webapp","status":"running","active":true,"provider":"claudeAgent","model":"claude-opus-5-5","open_pull_requests":1,"link":"t3-thread://v2/2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a/6f1c2a4e-8d3b-4f7a-9c21-0b5e7d9a3f10","created_at":"2026-12-02T16:20:00Z","updated_at":"2026-12-03T09:41:07Z"}`
	subagent = `{"id":"thread:delegated-task:task%3A1","title":"Write the tests","project_id":"0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3","project":"webapp","status":"waiting","active":true,"parent_id":"6f1c2a4e-8d3b-4f7a-9c21-0b5e7d9a3f10","subagent":true,"provider":"codex","model":"gpt-5.5","link":"t3-thread://v2/2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a/thread:delegated-task:task%3A1","created_at":"2026-12-03T09:00:00Z","updated_at":"2026-12-03T09:40:00Z"}`
	settled  = `{"id":"7a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d","title":"Tidy the zsh config","project_id":"5a4b3c2d-1e0f-4a9b-8c7d-6e5f4a3b2c1d","project":"dotfiles","status":"completed","active":false,"settled":true,"provider":"claudeAgent","model":"claude-sonnet-5-5","created_at":"2026-12-01T08:00:00Z","updated_at":"2026-12-02T12:00:00Z"}`
	snoozed  = `{"id":"8b3c4d5e-6f70-4b8c-9d0e-1f2a3b4c5d6e","title":"Fix the login redirect","project_id":"0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3","project":"webapp","status":"idle","active":false,"snoozed":true,"provider":"claudeAgent","model":"claude-opus-5-5","created_at":"2026-11-30T10:00:00Z","updated_at":"2026-12-01T10:00:00Z"}`
)

func TestThreads(t *testing.T) {
	for _, tc := range []struct{ params, want string }{
		{`{}`, `{"threads":[` + running + `,` + subagent + `,` + settled + `,` + snoozed + `],"total":4}`},
		{`{"active_only":true}`, `{"threads":[` + running + `,` + subagent + `],"total":2}`},
		{`{"project":"` + webapp + `"}`, `{"threads":[` + running + `,` + subagent + `,` + snoozed + `],"total":3}`},
		{`{"project":"/home/me/Projects/webapp/"}`, `{"threads":[` + running + `,` + subagent + `,` + snoozed + `],"total":3}`},
		{`{"project":"` + dotfiles + `","active_only":true}`, `{"threads":[],"total":0}`},
		{`{"limit":2}`, `{"threads":[` + running + `,` + subagent + `],"total":4,"truncated":true}`},
	} {
		t.Run(tc.params, func(t *testing.T) {
			fake := live(t)
			c := start(t, fake)
			res, e := call(t, c, "t3.threads", tc.params)
			if e != nil {
				t.Fatal(e)
			}
			sameJSON(t, "t3.threads "+tc.params, res, tc.want)
		})
	}
}

// TestThreadsFilters sends T3 the filters, rather than filtering after.
func TestThreadsFilters(t *testing.T) {
	fake := live(t)
	c := start(t, fake)
	if _, e := call(t, c, "t3.threads", `{"project":"`+webapp+`","active_only":true,"limit":5}`); e != nil {
		t.Fatal(e)
	}
	want := `t3_thread_list {"projectId":"` + webapp + `","statuses":["preparing","queued","starting","running","waiting"],"limit":5}`
	if !slices.Contains(fake.Calls(), want) {
		t.Errorf("T3 was called %q, want %s", fake.Calls(), want)
	}
}

func TestThreadsPaged(t *testing.T) {
	fake := live(t)
	for i := range 250 {
		fake.threads = append(fake.threads, t3.Thread{ThreadID: fmt.Sprintf("t%03d", i), ProjectID: webapp, Status: "idle"})
	}
	c := start(t, fake)
	res, e := call(t, c, "t3.threads", `{"limit":500}`)
	if e != nil {
		t.Fatal(e)
	}
	var got t3api.Threads
	json.Unmarshal(res, &got)
	if len(got.Threads) != 254 || got.Total != 254 || got.Truncated || got.Threads[253].ID != "t249" {
		t.Errorf("t3.threads = %d threads of %d (truncated %v)", len(got.Threads), got.Total, got.Truncated)
	}
	res, _ = call(t, c, "t3.threads", `{"limit":150}`)
	json.Unmarshal(res, &got)
	if len(got.Threads) != 150 || got.Total != 254 || !got.Truncated {
		t.Errorf("t3.threads limit 150 = %d threads of %d (truncated %v)", len(got.Threads), got.Total, got.Truncated)
	}
}

func TestThreadsBadParams(t *testing.T) {
	fake := live(t)
	c := start(t, fake)
	for _, tc := range []struct {
		params, field string
		code          rpc.ErrorCode
	}{
		{`{"limit":0}`, "limit", rpc.CodeBadRequest},
		{`{"limit":501}`, "limit", rpc.CodeBadRequest},
		{`{"project":"nope"}`, "project", rpc.CodeNotFound},
		{`{"project":"/home/me"}`, "project", rpc.CodeNotFound},
		// A deleted project is no project.
		{`{"project":"9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b"}`, "project", rpc.CodeNotFound},
		{`{"status":"running"}`, "status", rpc.CodeBadRequest},
	} {
		if res, e := call(t, c, "t3.threads", tc.params); e == nil || e.Data.Code != tc.code || e.Data.Field != tc.field {
			t.Errorf("t3.threads %s = %s, %v; want %s on %s", tc.params, res, e, tc.code, tc.field)
		}
	}
	for _, k := range fake.Calls() {
		if strings.HasPrefix(k, t3.ToolThreadList) {
			t.Errorf("a bad call reached T3: %s", k)
		}
	}
}

// TestNoToken fails listing projects and threads with refused, saying how
// to issue a token.
func TestNoToken(t *testing.T) {
	fake := live(t)
	fake.openErr = fmt.Errorf("%w: /home/me/.local/state/atelier/t3-token doesn't exist", t3.ErrNoToken)
	c := start(t, fake)
	for _, m := range []string{"t3.projects", "t3.threads"} {
		_, e := call(t, c, m, "")
		if e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "t3 auth session issue --scope orchestration:read") {
			t.Errorf("%s without a token = %v, want refused saying how to issue one", m, e)
		}
	}
}

func TestToolFailure(t *testing.T) {
	fake := live(t)
	fake.callErr = func(tool string) error {
		return &t3.ToolError{Tool: tool, Message: "The database is busy."}
	}
	c := start(t, fake)
	for _, m := range []string{"t3.status", "t3.projects", "t3.threads"} {
		if _, e := call(t, c, m, ""); e == nil || e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, "The database is busy.") {
			t.Errorf("%s with T3 failing = %v, want unavailable", m, e)
		}
	}
}

func TestT3GoneMeanwhile(t *testing.T) {
	fake := live(t)
	c := start(t, fake)
	if _, e := call(t, c, "server.status", ""); e != nil {
		t.Fatal(e)
	}
	// T3 stops after the probe: the call fails unavailable, and the next
	// call checks again, finding it gone.
	fake.setDown(t3.ErrNotRunning)
	if _, e := call(t, c, "t3.threads", ""); e == nil || e.Data.Code != rpc.CodeUnavailable {
		t.Errorf("t3.threads once T3 stopped = %v, want unavailable", e)
	}
	if _, e := call(t, c, "t3.status", ""); e == nil || e.Data.Code != rpc.CodeNotSupported {
		t.Errorf("t3.status after that = %v, want not_supported", e)
	}
}
