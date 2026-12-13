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

	// The app sends its bundled registration as provider.register's params.
	params := compactJSON(t, macFile(t, "Sources", "AtelierKit", "Provider", "provider-register.json"))
	got := result[Registered](t, p.register(string(params)))
	want := []string{"mac.app.open", "mac.notify", "mac.space.focus", "mac.space.list", "mac.window.focus", "mac.window.list"}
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

	// A peer's call reaches the app with its params unchanged, and the
	// app's answer is the call's.
	checkForward := func(method, params, reply string) {
		t.Helper()
		call := asyncCall(ts.serve, method, params, nil)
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
			checkForward(m.Name, string(ex.Params), string(ex.Result))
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
	checkForward("mac.notify", `{"title":"hi"}`, `{"delivered":true}`)
	for _, field := range []string{"subtitle", "body"} {
		reject("mac.notify", fmt.Sprintf(`{"title":"hi",%q:null}`, field), field)
	}

	for method, values := range map[string]map[string]string{
		"mac.app.open":    {"bundle_id": `"com.apple.Safari"`, "name": `"Safari"`},
		"mac.space.focus": {"position": "2", "desktop": "2"},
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
