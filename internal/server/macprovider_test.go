package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

	_, r := ts.serve.call(t, "server.status", struct{}{}, ownerHeader(owner))
	if caps := result[Status](t, r).Capabilities; !slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v, want mac", caps)
	}
	// Every method's schemas and examples made it into the catalog as sent.
	for _, name := range want {
		_, r := ts.serve.call(t, "help.method", map[string]string{"method": name}, ownerHeader(owner))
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
			call := asyncCall(ts.serve, m.Name, string(ex.Params), ownerHeader(owner))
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
		_, r := ts.serve.call(t, method, json.RawMessage(params), ownerHeader(owner))
		wantCode(t, fmt.Sprintf("%s %s", method, params), r, rpc.CodeBadRequest)
	}

	// Quitting the app drops mac.* and its capability.
	p.close()
	testutil.WaitFor(t, 5*time.Second, func() bool { return ts.waiting("mac") == -1 })
	_, r = ts.serve.call(t, "server.status", struct{}{}, ownerHeader(owner))
	if caps := result[Status](t, r).Capabilities; slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v after the app quit, want no mac", caps)
	}
}
