package rexapi_test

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
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/rexapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

const (
	work    = "session:01a22771-ea37-795a-b0fd-5c4e6465bccd"
	scratch = "session:01a23300-0000-7000-8000-000000000001"
	editor  = "window:01a22771-ea4d-763f-94c2-95f983605986"
	shell   = "block:01a22771-ea37-7ca4-b579-f8f151929c77"
	ssh     = "block:01a22771-ea37-7ca4-b579-f8f151929c78"
	logs    = "block:01a23194-cbb1-79dc-8e98-bd9b697f5cea"
)

// fakeRex is a scripted Rex control API. It never runs rex. Each call is
// looked up by its method and args, as JSON, and answered with JSON, a
// fixture from testdata, an error, or nothing.
type fakeRex struct {
	// down, when set, is every call's error, as when rex is missing or no
	// server runs.
	down error
	// answers maps "method args" to a JSON string, a fixture, an error, a
	// func returning one, or nil.
	answers map[string]any

	mu    sync.Mutex
	calls []string
}

// fixture is a file in testdata, for a large payload captured from Rex.
type fixture string

func key(method string, args any) string {
	if args == nil {
		args = struct{}{}
	}
	b, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return method + " " + string(b)
}

func blockKey(session, block, method string) string {
	return key(rex.MethodBlockMethod, rex.BlockMethodArgs{SessionID: session, BlockID: block, Method: method})
}

func (f *fakeRex) Call(_ context.Context, method string, args, result any) error {
	k := key(method, args)
	f.mu.Lock()
	f.calls = append(f.calls, k)
	down := f.down
	f.mu.Unlock()
	if down != nil {
		return down
	}
	answer, ok := f.answers[k]
	if !ok {
		return &rex.Error{Code: "method_not_found", Message: "the fake Rex has no answer for " + k}
	}
	var data []byte
	switch a := answer.(type) {
	case error:
		return a
	case func() error:
		return a()
	case nil:
		return nil
	case string:
		data = []byte(a)
	case fixture:
		var err error
		if data, err = os.ReadFile(filepath.Join("testdata", string(a))); err != nil {
			return err
		}
	default:
		panic(fmt.Sprintf("bad answer %T", answer))
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(data, result)
}

func (f *fakeRex) setDown(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = err
}

func (f *fakeRex) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// live is a Rex with two sessions, the second closed between session.list
// and session.view, so it's left out.
func live() *fakeRex {
	return &fakeRex{answers: map[string]any{
		key(rex.MethodServerVersion, nil):                               `{"rex_version":"0.1.0-snapshot.2714","platform":"linux_amd64","commit":"165f3ad2b40cf9a11299bd2351530017b275a08b","api_revision":27}`,
		key(rex.MethodServerStatus, nil):                                fixture("server.status.json"),
		key(rex.MethodSessionList, nil):                                 `{"sessions":[{"session_id":"` + work + `","label":"atelier"},{"session_id":"` + scratch + `","label":"scratch"}]}`,
		key(rex.MethodSessionView, rex.SessionArgs{SessionID: work}):    fixture("session.view.json"),
		key(rex.MethodSessionView, rex.SessionArgs{SessionID: scratch}): &rex.Error{Code: "session_not_found", Message: "session " + scratch + " not found"},

		blockKey(work, shell, rex.BlockProgramStatus): fixture("program_status.multi.json"),
		blockKey(work, shell, rex.BlockPwd):           `{"pwd":"file://ws1/home/me/Projects/atelier","owner":{"pid":19664,"name":"zsh"}}`,
		blockKey(work, shell, rex.BlockTitle):         `{"title":"claude","owner":{"pid":19664,"name":"claude"}}`,
		// A remote terminal, whose title can't be read: it closed meanwhile.
		blockKey(work, ssh, rex.BlockProgramStatus):  `{"records":[{"state":"done","app":"antigravity","effective_app":"antigravity","msg":"Finished.","updated_at":"2026-12-02T21:54:01.583404539-06:00"}]}`,
		blockKey(work, ssh, rex.BlockPwd):            `{"pwd":"/home/me"}`,
		blockKey(work, ssh, rex.BlockTitle):          &rex.Error{Code: "not_found", Message: "block not found"},
		blockKey(work, logs, rex.BlockProgramStatus): `{"records":[]}`,
		blockKey(work, logs, rex.BlockPwd):           `{}`,
		blockKey(work, logs, rex.BlockTitle):         `{"title":""}`,
	}}
}

func start(t *testing.T, fake *fakeRex) *client.Client {
	t.Helper()
	ts := testserver.Start(t)
	rexapi.Register(ts.Server, rexapi.Config{Client: fake})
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

// sameJSON fails the test unless got and want are the same JSON value.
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
		"not installed": rex.ErrNotInstalled,
		"not running":   rex.ErrNotRunning,
		"answering":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			fake := live()
			fake.down = down
			fake.answers[key(rex.MethodFocusBlock, rex.FocusBlockArgs{SessionID: work, BlockID: shell})] = nil
			c := start(t, fake)

			res, e := call(t, c, "server.status", "")
			if e != nil {
				t.Fatal(e)
			}
			var status struct{ Capabilities []string }
			json.Unmarshal(res, &status)
			if got := slices.Contains(status.Capabilities, "rex"); got != (down == nil) {
				t.Errorf("capabilities %v, want rex listed: %v", status.Capabilities, down == nil)
			}
			for _, m := range []struct{ method, params string }{
				{"rex.sessions", "{}"},
				{"rex.status", "{}"},
				{"rex.focus", `{"session":"` + work + `","block":"` + shell + `"}`},
			} {
				res, e := call(t, c, m.method, m.params)
				if down != nil {
					if e == nil || e.Data.Code != rpc.CodeNotSupported {
						t.Errorf("%s without Rex = %s, %v; want not_supported", m.method, res, e)
					}
					continue
				}
				if e != nil {
					t.Errorf("%s with Rex = %v", m.method, e)
				}
			}
			if down != nil {
				// Only the probe touched Rex, once: its answer is kept.
				if got, want := fake.Calls(), []string{key(rex.MethodServerVersion, nil)}; !slices.Equal(got, want) {
					t.Errorf("Rex was called %q, want only %q", got, want)
				}
			}
		})
	}
}

const wantSessions = `{"sessions":[{
	"id":"session:01a22771-ea37-795a-b0fd-5c4e6465bccd","label":"atelier",
	"windows":[
		{"id":"window:01a22771-ea4d-763f-94c2-95f983605986","label":"editor","active":true,"blocks":[
			{"id":"block:01a22771-ea37-7ca4-b579-f8f151929c77","label":"shell","creator":"com.superlogical.terminal","focused":true,
			 "title":"claude","cwd":"/home/me/Projects/atelier",
			 "agent":{"id":"build/test","state":"blocked","kind":"permission","app":"claude","title":"test","message":"Allow Bash: go test ./...?","updated_at":"2026-12-03T09:41:07Z",
			  "records":[
				{"state":"working","app":"claude","message":"Running the tests","progress":40,"updated_at":"2026-12-03T09:40:00.123456789-06:00"},
				{"id":"build","state":"done","app":"claude","title":"build","updated_at":"2026-12-03T09:39:00Z"},
				{"id":"build/test","state":"blocked","kind":"permission","app":"claude","title":"test","message":"Allow Bash: go test ./...?","updated_at":"2026-12-03T09:41:07Z"}]}},
			{"id":"block:01a22771-ea37-7ca4-b579-f8f151929c78","label":"ssh","creator":"com.superlogical.terminal","focused":false,"remote":true,
			 "cwd":"/home/me",
			 "agent":{"state":"done","app":"antigravity","message":"Finished.","updated_at":"2026-12-02T21:54:01.583404539-06:00"}},
			{"id":"block:01a22771-ea37-7ca4-b579-f8f151929c79","label":"files","creator":"com.superlogical.fs","focused":false,"floating":true}]},
		{"id":"window:01a23194-cbb4-7bf3-b2b9-642ffc7c0eb6","label":"logs","active":false,"blocks":[
			{"id":"block:01a23194-cbb1-79dc-8e98-bd9b697f5cea","label":"shell","creator":"com.superlogical.terminal","focused":true}]}]}]}`

func TestSessions(t *testing.T) {
	fake := live()
	c := start(t, fake)
	res, e := call(t, c, "rex.sessions", "")
	if e != nil {
		t.Fatal(e)
	}
	sameJSON(t, "rex.sessions", res, wantSessions)
	// Only terminals' details are read.
	for _, k := range fake.Calls() {
		if k == blockKey(work, "block:01a22771-ea37-7ca4-b579-f8f151929c79", rex.BlockTitle) {
			t.Errorf("read a title from a block that isn't a terminal")
		}
	}
}

func TestSessionsEmpty(t *testing.T) {
	fake := live()
	fake.answers[key(rex.MethodSessionList, nil)] = `{}`
	c := start(t, fake)
	res, e := call(t, c, "rex.sessions", "")
	if e != nil || string(res) != `{"sessions":[]}` {
		t.Errorf("rex.sessions with none = %s, %v", res, e)
	}
}

func TestStatus(t *testing.T) {
	fake := live()
	c := start(t, fake)
	res, e := call(t, c, "rex.status", "")
	if e != nil {
		t.Fatal(e)
	}
	sameJSON(t, "rex.status", res, `{"version":"0.1.0-snapshot.2714","api_revision":27,"platform":"linux_amd64","pid":13257,
		"started_at":"2026-11-29T12:55:24.634772176Z","sessions":1,"windows":2,"blocks":4,
		"agents":{"working":0,"blocked":1,"error":0,"done":1,"idle":0}}`)
	// It reads only what it sums up: no cwds or titles.
	for _, k := range fake.Calls() {
		if strings.Contains(k, `"method":"pwd"`) || strings.Contains(k, `"method":"title"`) {
			t.Errorf("rex.status read %s", k)
		}
	}
}

func TestRexGoneMeanwhile(t *testing.T) {
	fake := live()
	c := start(t, fake)
	if _, e := call(t, c, "server.status", ""); e != nil {
		t.Fatal(e)
	}
	// Rex stops after the probe: the call fails unavailable, and the next
	// call checks again, finding it gone.
	fake.setDown(rex.ErrNotRunning)
	if _, e := call(t, c, "rex.sessions", ""); e == nil || e.Data.Code != rpc.CodeUnavailable {
		t.Errorf("rex.sessions once Rex stopped = %v, want unavailable", e)
	}
	if _, e := call(t, c, "rex.status", ""); e == nil || e.Data.Code != rpc.CodeNotSupported {
		t.Errorf("rex.status after that = %v, want not_supported", e)
	}
}

// TestRexGoneMidway fails a read when Rex stops while terminals' details
// are read, rather than listing them without, and drops the capability.
func TestRexGoneMidway(t *testing.T) {
	for _, method := range []string{"rex.sessions", "rex.status"} {
		t.Run(method, func(t *testing.T) {
			fake := live()
			fake.answers[blockKey(work, shell, rex.BlockProgramStatus)] = func() error {
				fake.setDown(rex.ErrNotRunning)
				return rex.ErrNotRunning
			}
			c := start(t, fake)
			if _, e := call(t, c, method, ""); e == nil || e.Data.Code != rpc.CodeUnavailable {
				t.Errorf("%s with Rex stopping midway = %v, want unavailable", method, e)
			}
			if _, e := call(t, c, method, ""); e == nil || e.Data.Code != rpc.CodeNotSupported {
				t.Errorf("%s after that = %v, want not_supported", method, e)
			}
		})
	}
}

// TestBlockFailureFails fails a read on a block's error other than its
// being gone, rather than listing the block without its details.
func TestBlockFailureFails(t *testing.T) {
	fake := live()
	fake.answers[blockKey(work, logs, rex.BlockPwd)] = &rex.Error{Code: "internal", Message: "boom"}
	c := start(t, fake)
	if _, e := call(t, c, "rex.sessions", ""); e == nil || e.Data.Code != rpc.CodeUnavailable {
		t.Errorf("rex.sessions with a block failing = %v, want unavailable", e)
	}
}

func TestFocus(t *testing.T) {
	fake := live()
	focusShell := key(rex.MethodFocusBlock, rex.FocusBlockArgs{SessionID: work, BlockID: shell})
	focusEditor := key(rex.MethodFocusWindow, rex.FocusWindowArgs{SessionID: work, WindowID: editor})
	fake.answers[focusShell] = nil
	fake.answers[focusEditor] = nil
	c := start(t, fake)

	res, e := call(t, c, "rex.focus", `{"session":"`+work+`","block":"`+shell+`"}`)
	if e != nil {
		t.Fatal(e)
	}
	sameJSON(t, "rex.focus block", res, `{"focused":true,"target":{"session":"`+work+`","block":"`+shell+`"}}`)
	res, e = call(t, c, "rex.focus", `{"session":"`+work+`","window":"`+editor+`"}`)
	if e != nil {
		t.Fatal(e)
	}
	sameJSON(t, "rex.focus window", res, `{"focused":true,"target":{"session":"`+work+`","window":"`+editor+`"}}`)

	calls := slices.DeleteFunc(fake.Calls(), func(k string) bool { return k == key(rex.MethodServerVersion, nil) })
	if want := []string{focusShell, focusEditor}; !slices.Equal(calls, want) {
		t.Errorf("Rex was called %q, want %q", calls, want)
	}
}

func TestFocusRefusesBadTargets(t *testing.T) {
	fake := live()
	c := start(t, fake)
	for _, tc := range []struct{ params, field string }{
		{`{"block":"` + shell + `"}`, "session"},
		{`{"session":"work","block":"` + shell + `"}`, "session"},
		{`{"session":"` + work + `"}`, "block"},
		{`{"session":"` + work + `","window":"` + editor + `","block":"` + shell + `"}`, "window"},
		{`{"session":"` + work + `","block":"logs"}`, "block"},
		{`{"session":"` + work + `","block":"--wrap"}`, "block"},
		{`{"session":"` + work + `","block":"block:a b"}`, "block"},
		{`{"session":"` + work + `","block":"` + editor + `"}`, "block"},
		{`{"session":"` + work + `","window":"2"}`, "window"},
		{`{"session":"` + work + `","window":"window:x\n"}`, "window"},
		{`{"session":"` + work + `","pane":"x"}`, "pane"},
	} {
		res, e := call(t, c, "rex.focus", tc.params)
		if e == nil || e.Data.Code != rpc.CodeBadRequest || e.Data.Field != tc.field {
			t.Errorf("rex.focus %s = %s, %v; want bad_request on %s", tc.params, res, e, tc.field)
		}
	}
	for _, k := range fake.Calls() {
		if k != key(rex.MethodServerVersion, nil) {
			t.Errorf("a bad target reached Rex: %s", k)
		}
	}
}

func TestFocusNotFound(t *testing.T) {
	fake := live()
	gone := "block:01a22771-0000-7000-8000-0000000000ff"
	fake.answers[key(rex.MethodFocusBlock, rex.FocusBlockArgs{SessionID: work, BlockID: gone})] = &rex.Error{Code: "not_found", Message: "block not found"}
	fake.answers[key(rex.MethodFocusBlock, rex.FocusBlockArgs{SessionID: scratch, BlockID: shell})] = &rex.Error{Code: "session_not_found", Message: "session not found"}
	c := start(t, fake)
	for _, tc := range []struct{ params, field string }{
		{`{"session":"` + work + `","block":"` + gone + `"}`, "block"},
		{`{"session":"` + scratch + `","block":"` + shell + `"}`, "session"},
	} {
		if _, e := call(t, c, "rex.focus", tc.params); e == nil || e.Data.Code != rpc.CodeNotFound || e.Data.Field != tc.field {
			t.Errorf("rex.focus %s = %v; want not_found on %s", tc.params, e, tc.field)
		}
	}
}
