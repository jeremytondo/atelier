package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestJumpMigration(t *testing.T) {
	f, q := approvalFixture(t)
	var node atomic.Value
	node.Store("nPhone")
	h := &host{home: f.home, supported: true, verify: f.verify, capacity: f.capacity, cloneFile: fakeClone}
	ts := testserver.StartWith(t, testserver.Options{Configure: h.register,
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "nMac", DNSName: "mini.example.ts.net.", TailscaleIPs: []string{"127.0.0.1"}, UserID: 1}, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "test"}}}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: node.Load().(string), User: 1}, UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "test"}}, nil
		}})
	f.host = h
	f.c = testclient.New(t, ts)
	q.HostID = h.id
	cfg := policyFile{policy: policy{HostID: h.id, SessionImage: f.image}, Sessions: new(true)}
	save := func() { write(t, f.policyFile, encode(cfg)) }
	save()
	req := f.prepareForTest(t, q, "needs_owner")
	ref := encode(requestRef{h.id, req.ID})
	link := func() string {
		raw, e := testclient.Call(t, f.c, "mac_test.console", ref)
		var l consoleLink
		if e != nil || json.Unmarshal(raw, &l) != nil {
			return ""
		}
		return l.URL
	}
	blocked := func(why string) {
		t.Helper()
		if _, e := testclient.Call(t, f.c, "mac_test.console", ref); e == nil || !strings.Contains(e.Message, why) {
			t.Fatalf("expected sanitized console blocker for %s", why)
		}
	}
	blocked("console.jump")
	installer := "approved"
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	cfg.Console = &consolePolicy{Nodes: []string{"nPhone", "nLaptop"}, SHA256: hash("old helper"), Projects: map[string]projectRule{q.Image: {q.AppName, q.TeamID, q.BundleID, q.Permissions, hash(installer)}}}
	save()
	blocked("console.jump")
	if got := f.inventory(t).Pending[0]; got.State != "needs_owner" || got.ID != req.ID || !strings.Contains(got.Next, "console.jump") {
		t.Fatal("helper-only policy advertised an unusable link or lost the request")
	}
	raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Requirements: Requirements{Image: "clean"}, Host: "@self"}))
	var clean selection
	if e != nil || json.Unmarshal(raw, &clean) != nil || clean.Selected == nil || clean.Selected.Image != f.image {
		t.Fatal("revision 13 policy blocked clean selection")
	}
	origin := "http://" + ts.Tailnet
	url := origin + server.ConsolePath + req.ID
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	browser := &http.Client{Transport: &http.Transport{}}
	defer browser.CloseIdleConnections()
	get := func(url string, want int) bool {
		t.Helper()
		r, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		resp, err := browser.Do(r)
		if err != nil {
			t.Fatal("browser request failed")
		}
		defer resp.Body.Close()
		page, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("HTTP %d want %d", resp.StatusCode, want)
		}
		if want == 200 && (!strings.Contains(string(page), "Start preparation") || !strings.Contains(string(page), "Demo App.app") || resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'")) {
			t.Fatal("console disclosure controls")
		}
		return resp.Close
	}
	get(url, 404)
	cfg.Candidate = &candidatePolicy{q.Requirements, req.ID, f.image, *q.Artifact, hash(installer)}
	save()
	if got := f.inventory(t).Pending[0]; got.State != "awaiting_owner" || got.ID != req.ID {
		t.Fatal("local attendance unavailable during migration")
	}
	blocked("console.jump")
	cfg.Candidate = nil
	cfg.Console.Jump = &jumpPolicy{Clean: f.image, Bridge: hash("bridge"), Config: hash("config"), Disk: hash("disk"), NVRAM: hash("nvram")}
	save()
	blocked("installer")
	write(t, filepath.Join(f.home, ".config/atelier/mac-test-demo.sh"), installer)
	for _, name := range vmNames {
		write(t, filepath.Join(h.seedPath(), name), "stopped")
	}
	binary := filepath.Join(f.home, ".config/atelier/mac-test-jump")
	write(t, binary, "changed")
	if os.Chmod(binary, 0700) != nil {
		t.Fatal("bridge fixture")
	}
	blocked("bridge")
	// Installing only the bridge does not change inventory or preflight.
	snapshot := func() string {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Requirements: q.Requirements, Host: "@self"}))
		inv := f.inventory(t)
		if e != nil || inv.Active || len(inv.Pending) != 1 || inv.Pending[0].ID != req.ID || inv.Pending[0].State != "console_eligible" {
			t.Fatal("unexpected setup state")
		}
		return encode(inv) + string(raw)
	}
	before := snapshot()
	write(t, binary, "bridge")
	if link() != url || snapshot() != before || !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("private lookup did not recover independently of project readiness")
	}
	pinned := filepath.Join(f.root, requestDir, req.ID+".zip")
	if os.Remove(pinned) != nil {
		t.Fatal("missing request copy")
	}
	blocked("request ZIP")
	if got := f.prepareForTest(t, q, "console_eligible", req.ID); got.ID != req.ID {
		t.Fatal("restoring the identical build replaced the request")
	}
	// A failed lookup must not poison browser retries. Even two allowed
	// devices must authenticate on separate connections.
	node.Store("")
	if !get(url, 404) {
		t.Fatal("connection kept open after missing identity")
	}
	node.Store("nLaptop")
	get(url, 200)
	node.Store("nPhone")
	if !get(url, 404) {
		t.Fatal("connection kept open after changed identity")
	}
	get(url, 200)
	cfg.Peer = "nPhone"
	save()
	get(url, 404)
	cfg.Peer = "nBuilder"
	save()
	get(origin+"/ws", 403)
	if f.inventory(t).Active || !absent(f.workspace) {
		t.Fatal("GET booted guest")
	}
	// An old tab must never be able to start a guest by upgrading.
	r, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	r.Header.Set("Origin", origin)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	resp, err := browser.Do(r)
	if err != nil {
		t.Fatal("upgrade probe failed")
	}
	resp.Body.Close()
	if resp.StatusCode != 404 || f.inventory(t).Active || !absent(f.workspace) {
		t.Fatal("obsolete browser upgrade accepted")
	}
}
