package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// macFile reads a file of Atelier.app's in mac/, which its own tests read
// too.
func macFile(t *testing.T, elem ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "mac"}, elem...)...))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func compactJSON(t *testing.T, data []byte) json.RawMessage {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, data); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestMacAppProvider registers mac.* exactly as Atelier.app does, then
// forwards each method's examples from a peer and answers them with the
// examples' results, as the app does.
func TestMacAppProvider(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)

	// The app checks this connection before sharing any local actions.
	status := result[Status](t, p.call("server.status", struct{}{}))
	doc := result[rpc.MethodDoc](t, p.call("help.method", map[string]string{"method": "provider.register"}))
	item := doc.Params.Properties["methods"].Items
	if status.APIRevision < 10 || status.APIMinRevision > 10 || !doc.Available ||
		!slices.Contains(item.Required, "access") ||
		!slices.Equal(item.Properties["access"].Enum, []string{"admitted", "local_only"}) {
		t.Fatalf("Mac registration cannot verify access: %+v, %+v", status, item)
	}

	// The app sends its bundled registration as provider.register's params.
	params := compactJSON(t, macFile(t, "Sources", "AtelierKit", "Provider", "provider-register.json"))
	got := result[Registered](t, p.register(string(params)))
	want := []string{
		"mac.app.focus", "mac.app.open", "mac.config.check", "mac.config.init",
		"mac.config.path", "mac.config.reload", "mac.config.show",
		"mac.desktop.create", "mac.desktop.name", "mac.notify", "mac.setup",
		"mac.space.focus", "mac.space.list", "mac.space.move",
		"mac.space.next", "mac.space.previous", "mac.space.shift",
		"mac.window.arrange", "mac.window.cycle", "mac.window.focus",
		"mac.window.list", "mac.window.move",
	}
	if !got.Registered || got.Namespace != "mac" || !slices.Equal(got.Methods, want) {
		t.Fatalf("provider.register = %+v, want %v", got, want)
	}

	_, r := ts.serve.call(t, "server.status", struct{}{}, nil)
	if caps := result[Status](t, r).Capabilities; !slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v, want mac", caps)
	}
	// Every method's schemas and examples made it into the catalog as sent.
	docs := map[string]rpc.MethodDoc{}
	for _, name := range want {
		_, r := ts.serve.call(t, "help.method", map[string]string{"method": name}, nil)
		doc := result[rpc.MethodDoc](t, r)
		docs[name] = doc
		if doc.Capability != "mac" || doc.Summary == "" || doc.Params.AdditionalProperties != false {
			t.Errorf("help.method %s = %+v", name, doc)
		}
	}

	// Only allowed calls reach the app. The forwarded params and the
	// returned result must both survive unchanged.
	checkForward := func(method, params, reply string) {
		t.Helper()
		client := ts.serve
		if method == "mac.setup" || method == "mac.config.init" || method == "mac.config.reload" {
			if doc := docs[method]; doc.Available || doc.UnavailableReason != "local_only" {
				t.Fatalf("peer discovery: %+v", doc)
			}
			select {
			case req := <-p.reqs:
				t.Fatalf("peer write forwarded: %s", req.Method)
			case r := <-asyncCall(ts.serve, method, params, nil):
				wantCode(t, method, r, rpc.CodeRefused)
			case <-time.After(5 * time.Second):
				t.Fatal("no response to peer write")
			}
			client = ts.socket
		}
		call := asyncCall(client, method, params, nil)
		req := p.next()
		if req.Method != method || string(req.Params) != params {
			t.Fatalf("forwarded %s %s, want %s %s", req.Method, req.Params, method, params)
		}
		p.answer(req, "result", reply)
		if r := wait(t, call); r.Error != nil || string(r.Result) != reply {
			t.Errorf("%s = %s %+v, want %s", method, r.Result, r.Error, reply)
		}
	}
	var reg struct {
		Methods []struct {
			Name     string `json:"name"`
			Examples []struct {
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
			} `json:"examples"`
		} `json:"methods"`
	}
	if err := json.Unmarshal(params, &reg); err != nil {
		t.Fatal(err)
	}
	examples := 0
	for _, m := range reg.Methods {
		for _, ex := range m.Examples {
			examples++
			reply := string(ex.Result)
			// Paths and full reports vary with the app's environment.
			switch m.Name {
			case "mac.config.path":
				reply = `{"path":"/tmp/config.toml"}`
			case "mac.config.show":
				reply = `{"report":"Theme: system","theme":"system","problems":[]}`
			}
			checkForward(m.Name, string(ex.Params), reply)
		}
	}
	if examples == 0 {
		t.Error("provider-register.json has no examples")
	}

	// Form requests from help.method. A bad request must never reach the app.
	reject := func(method, params, field string, hints ...string) {
		t.Helper()
		select {
		case req := <-p.reqs:
			t.Fatalf("invalid call was forwarded: %s %s", req.Method, req.Params)
		case r := <-asyncCall(ts.serve, method, params, nil):
			if r.Error == nil || r.Error.Data.Code != rpc.CodeBadRequest || r.Error.Data.Field != field {
				t.Fatalf("%s %s: want bad_request on %s, got %+v", method, params, field, r)
			}
			for _, hint := range hints {
				if !strings.Contains(r.Error.Message, hint) {
					t.Errorf("%s %s: missing %q in %v", method, params, hint, r.Error)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no response to invalid call")
		}
	}
	reject("mac.desktop.create", `{"name":null}`, "name")
	reject("mac.desktop.name", `{"name":"Dev","desktop":0}`, "desktop")
	reject("mac.window.focus", `{"slot":1,"id":4294967296}`, "id")
	reject("mac.window.arrange", `{"arrangement":"unknown"}`, "arrangement")
	reject("mac.config.path", `{"path":"/tmp/other"}`, "path")
	checkForward("mac.notify", `{"title":"hi"}`, `{"delivered":true}`)
	for _, field := range []string{"subtitle", "body"} {
		reject("mac.notify", fmt.Sprintf(`{"title":"hi",%q:null}`, field), field)
	}

	for method, values := range map[string]map[string]string{
		"mac.app.focus":   {"bundle_id": `"com.apple.Safari"`, "name": `"Safari"`},
		"mac.app.open":    {"bundle_id": `"com.apple.Safari"`, "name": `"Safari"`},
		"mac.space.focus": {"position": "2", "desktop": "2"},
		"mac.space.shift": {"offset": "-1", "position": "1"},
		"mac.window.move": {"offset": "-1", "slot": "1"},
	} {
		choices := docs[method].Params.OneOf
		if len(choices) != 2 {
			t.Fatalf("%s choices = %v", method, choices)
		}
		a, b := choices[0].Required[0], choices[1].Required[0]
		if a == b || values[a] == "" || values[b] == "" {
			t.Fatalf("%s choices = %v", method, choices)
		}
		reject(method, "{}", a, "exactly one", a, b)
		reject(method, fmt.Sprintf(`{%q:%s,%q:%s}`, a, values[a], b, values[b]), b, "exactly one", a, b)
		for _, name := range []string{a, b} {
			params := fmt.Sprintf(`{%q:%s}`, name, values[name])
			checkForward(method, params, string(docs[method].Examples[0].Result))
		}
	}
	for method, names := range map[string][]string{
		"mac.space.focus": {"position", "desktop"}, "mac.window.focus": {"slot"},
	} {
		for _, name := range names {
			prop := docs[method].Params.Properties[name]
			if prop.Minimum == nil || *prop.Minimum != 1 || prop.Maximum == nil || *prop.Maximum != math.MaxInt64 {
				t.Fatalf("%s %s: missing bounds in %+v", method, name, prop)
			}
			reject(method, fmt.Sprintf(`{%q:%d}`, name, *prop.Minimum-1), name, "at least 1")
			reject(method, fmt.Sprintf(`{%q:%d}`, name, uint64(*prop.Maximum)+1), name, "at most")
		}
	}

	for method, params := range map[string]string{
		"mac.notify":       `{"title":"x","sound":true}`,
		"mac.app.focus":    `{"path":"/Applications/Safari.app"}`,
		"mac.app.open":     `{"path":"/Applications/Safari.app"}`,
		"mac.space.focus":  `{"position":"2"}`,
		"mac.window.focus": `{}`,
		"mac.window.list":  `{"all":true}`,
	} {
		_, r := ts.serve.call(t, method, json.RawMessage(params), nil)
		wantCode(t, fmt.Sprintf("%s %s", method, params), r, rpc.CodeBadRequest)
	}

	// Quitting the app drops mac.* and its capability.
	p.close()
	testutil.WaitFor(t, 5*time.Second, func() bool { return ts.waiting("mac") == -1 })
	_, r = ts.serve.call(t, "server.status", struct{}{}, nil)
	if caps := result[Status](t, r).Capabilities; slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v after the app quit, want no mac", caps)
	}
}

func TestMacProviderLiveResults(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)
	result[Registered](t, p.register(string(macFile(t, "Sources", "AtelierKit", "Provider", "provider-register.json"))))

	for listener, c := range map[string]*client{"local": ts.socket, "peer": ts.serve} {
		t.Run(listener, func(t *testing.T) {
			for name, reply := range map[string]string{
				"missing":         `{"on_desktop":true,"windows":[{"title":"private"}]}`,
				"type":            `{"on_desktop":"private","windows":[]}`,
				"top-level extra": `{"on_desktop":true,"windows":[],"private":1}`,
				"nested extra":    `{"on_desktop":true,"windows":[{"slot":1,"id":2,"app":"App","title":"private","focused":true,"visible":true,"private":1}]}`,
				"duplicate":       `{"on_desktop":"private","on_desktop":true,"windows":[]}`,
				"null":            `null`,
			} {
				call := asyncCall(c, "mac.window.list", `{}`, nil)
				p.answer(p.next(), "result", reply)
				r := wait(t, call)
				wantCode(t, name, r, rpc.CodeInternal)
				if r.Error != nil && (len(r.Result) != 0 || r.Error.Data.Field != "" ||
					strings.Contains(r.Error.Message, "private") || !strings.Contains(r.Error.Message, "mac.window.list")) {
					t.Errorf("%s: unsafe or unclear error: %+v", name, r)
				}
			}

			// desktop_number is optional on a full-screen Space. Keep the original integer.
			const spaces = `{"display":"first","spaces":[{"position":1,"id":9007199254740993,"name":"App","current":true}]}`
			call := asyncCall(c, "mac.space.list", `{}`, nil)
			p.answer(p.next(), "result", spaces)
			if r := wait(t, call); r.Error != nil || string(r.Result) != spaces {
				t.Errorf("mac.space.list = %s, %v", r.Result, r.Error)
			}

			// A provider's own error, even internal, must pass through unchanged.
			call = asyncCall(c, "mac.window.focus", `{"slot":1}`, nil)
			p.answer(p.next(), "error", `{"code":-32603,"message":"focus failed","data":{"code":"internal","field":"slot"}}`)
			want := rpc.NewError(rpc.CodeInternal, "focus failed").WithField("slot")
			if r := wait(t, call); r.Error == nil || *r.Error != *want {
				t.Errorf("provider error = %v, want %v", r.Error, want)
			}

			call = asyncCall(c, "mac.window.focus", `{"slot":2}`, nil)
			mutations := 0
			for {
				select {
				case req := <-p.reqs:
					mutations++
					if req.Method != "mac.window.focus" || mutations > 1 {
						t.Fatalf("unexpected request %s after %d focus calls", req.Method, mutations)
					}
					p.answer(req, "result", `{"focused":"private"}`)
				case r := <-call:
					if mutations != 1 || r.Error == nil || r.Error.Data.Code != rpc.CodeInternal ||
						!strings.Contains(r.Error.Message, "may have") || strings.Contains(r.Error.Message, "private") {
						t.Errorf("focus called %d times, got %s, %v", mutations, r.Result, r.Error)
					}
					return
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for focus")
				}
			}
		})
	}
}

// Stable app builds read this contract from the selected core tag.
func TestProviderAccessContract(t *testing.T) {
	data, err := os.ReadFile("provider-access.json")
	if err != nil {
		t.Fatal(err)
	}
	enum := rpc.SchemaFor[RegisterParams]().Properties["methods"].Items.Properties["access"].Enum
	raw, _ := json.Marshal(enum)
	testutil.SameJSON(t, "provider access", data, fmt.Sprintf(`{"api_revision":%d,"api_min_revision":%d,"access":%s}`, APIRevision, APIMinRevision, raw))
}
