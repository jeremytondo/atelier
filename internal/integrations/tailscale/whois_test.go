package tailscale

import (
	"net/netip"
	"testing"
)

func TestParseWhoIs(t *testing.T) {
	w, err := ParseWhoIs([]byte(`{
		"Node": {"ID": 12, "StableID": "nMAC", "Name": "mac.example.ts.net.", "User": 42, "Addresses": ["100.64.0.2/32", "fd7a:115c:a1e0::2/128"], "Hostinfo": {"OS": "macOS"}},
		"UserProfile": {"ID": 42, "LoginName": "me@example.com", "DisplayName": "Me"},
		"CapMap": {}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if w.Node.StableID != "nMAC" || w.Node.Name != "mac.example.ts.net." || w.Node.User != 42 || w.Node.Sharer != 0 || len(w.Node.Tags) != 0 {
		t.Errorf("Node = %+v", w.Node)
	}
	if w.UserProfile.LoginName != "me@example.com" || w.UserProfile.DisplayName != "Me" {
		t.Errorf("UserProfile = %+v", w.UserProfile)
	}
	for ip, want := range map[string]bool{
		"100.64.0.2":        true,
		"::ffff:100.64.0.2": true,
		"fd7a:115c:a1e0::2": true,
		"100.64.0.1":        false,
		"fd7a:115c:a1e0::1": false,
	} {
		if got := w.Node.HasIP(netip.MustParseAddr(ip)); got != want {
			t.Errorf("HasIP(%s) = %v, want %v", ip, got, want)
		}
	}
}

func TestParseWhoIsIncomplete(t *testing.T) {
	for _, doc := range []string{`{}`, `{"Node": {"StableID": "n1"}}`, `{"UserProfile": {"LoginName": "me@example.com"}}`, `not json`} {
		if w, err := ParseWhoIs([]byte(doc)); err == nil {
			t.Errorf("ParseWhoIs(%s) = %+v, want an error", doc, w)
		}
	}
}
