package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jeremytondo/atelier/internal/rpc"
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
// forwards a mac.notify from a peer and answers it as the app does.
func TestMacAppProvider(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)

	// The app sends its bundled registration as provider.register's params.
	params := compactJSON(t, macFile(t, "Sources", "AtelierKit", "Provider", "provider-register.json"))
	register, err := json.Marshal(rpc.Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "provider.register", Params: params})
	if err != nil {
		t.Fatal(err)
	}
	p.write(string(register))
	var resp rpc.Response
	select {
	case resp = <-p.resps:
	case <-p.done:
		t.Fatal("the connection ended before provider.register answered")
	}
	if string(resp.ID) != "1" {
		t.Fatalf("response id %s, want 1", resp.ID)
	}
	got := result[Registered](t, resp)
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

	// A peer's mac.notify reaches the app with its params unchanged, and
	// the app's answer is the call's.
	var notify struct {
		Request  rpc.Request     `json:"request"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(macFile(t, "Tests", "Fixtures", "mac-notify.json"), &notify); err != nil {
		t.Fatal(err)
	}
	notify.Request.Params = compactJSON(t, notify.Request.Params)
	call := asyncCall(ts.serve, "mac.notify", string(notify.Request.Params), ownerHeader(owner))
	fwd := p.next()
	if fwd.Method != "mac.notify" || !bytes.Equal(fwd.Params, notify.Request.Params) {
		t.Errorf("forwarded %s %s, want mac.notify %s", fwd.Method, fwd.Params, notify.Request.Params)
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(notify.Response, &answer); err != nil {
		t.Fatal(err)
	}
	answer["id"] = fwd.ID
	answer["result"] = compactJSON(t, answer["result"])
	msg, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	p.write(string(msg))
	if r := wait(t, call); r.Error != nil || string(r.Result) != string(answer["result"]) {
		t.Errorf("mac.notify = %s %+v, want %s", r.Result, r.Error, answer["result"])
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
	waitFor(t, func() bool { return ts.waiting("mac") == -1 })
	_, r = ts.serve.call(t, "server.status", struct{}{}, ownerHeader(owner))
	if caps := result[Status](t, r).Capabilities; slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v after the app quit, want no mac", caps)
	}
}
