package server

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	for _, name := range want {
		_, r := ts.serve.call(t, "help.method", map[string]string{"method": name}, nil)
		doc := result[rpc.MethodDoc](t, r)
		if doc.Capability != "mac" || doc.Summary == "" || doc.Params.AdditionalProperties != false {
			t.Errorf("help.method %s = %+v", name, doc)
		}
	}

	// A peer's call reaches the app with its params unchanged, and the
	// app's answer is the call's.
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
			call := asyncCall(ts.serve, m.Name, string(ex.Params), nil)
			fwd := p.next()
			if fwd.Method != m.Name || !bytes.Equal(fwd.Params, ex.Params) {
				t.Errorf("forwarded %s %s, want %s %s", fwd.Method, fwd.Params, m.Name, ex.Params)
			}
			p.answer(fwd, "result", string(ex.Result))
			if r := wait(t, call); r.Error != nil || string(r.Result) != string(ex.Result) {
				t.Errorf("%s = %s %+v, want %s", m.Name, r.Result, r.Error, ex.Result)
			}
		}
	}
	if examples == 0 {
		t.Error("provider-register.json has no examples")
	}

	// The app checks "exactly one of" itself, but the closed schemas stop
	// unknown params before they're forwarded.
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
