package tailscale

import (
	"net/netip"
	"testing"
)

func TestParseStatus(t *testing.T) {
	status, err := ParseStatus([]byte(`{
		"Version": "1.90.0",
		"BackendState": "Running",
		"Self": {"ID": "n1", "HostName": "ws1", "DNSName": "ws1.example.ts.net.", "UserID": 42, "Online": true},
		"User": {
			"42": {"ID": 42, "LoginName": "me@example.com", "DisplayName": "Me"},
			"7": {"ID": 7, "LoginName": "other@example.com", "DisplayName": "Other"}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !status.Running() {
		t.Error("Running() = false, want true")
	}
	if status.Self.DNSName != "ws1.example.ts.net." {
		t.Errorf("Self.DNSName = %q", status.Self.DNSName)
	}
	owner, ok := status.Owner()
	if !ok || owner.LoginName != "me@example.com" || owner.DisplayName != "Me" {
		t.Errorf("Owner() = %+v, %v; want me@example.com", owner, ok)
	}
}

func TestOwnerMissing(t *testing.T) {
	for name, doc := range map[string]string{
		"logged out":  `{"BackendState": "NeedsLogin"}`,
		"unknown uid": `{"BackendState": "Running", "Self": {"UserID": 9}, "User": {}}`,
		"tagged":      `{"BackendState": "Running", "Self": {"UserID": 9}, "User": {"9": {"ID": 9, "LoginName": "tagged-devices"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			status, err := ParseStatus([]byte(doc))
			if err != nil {
				t.Fatal(err)
			}
			if owner, ok := status.Owner(); ok {
				t.Errorf("Owner() = %+v, want none", owner)
			}
		})
	}
}

func TestNodeByIP(t *testing.T) {
	status, err := ParseStatus([]byte(`{
		"BackendState": "Running",
		"MagicDNSSuffix": "example.ts.net",
		"Self": {"DNSName": "ws1.example.ts.net.", "TailscaleIPs": ["100.64.0.1", "fd7a:115c:a1e0::1"]},
		"Peer": {"nodekey:2": {"DNSName": "mac.example.ts.net.", "TailscaleIPs": ["100.64.0.2"]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if status.MagicDNSSuffix != "example.ts.net" {
		t.Errorf("MagicDNSSuffix = %q", status.MagicDNSSuffix)
	}
	for ip, want := range map[string]string{
		"100.64.0.1":        "ws1.example.ts.net.",
		"fd7a:115c:a1e0::1": "ws1.example.ts.net.",
		"100.64.0.2":        "mac.example.ts.net.",
		"100.64.0.9":        "",
	} {
		n, ok := status.NodeByIP(netip.MustParseAddr(ip))
		switch {
		case want == "" && ok:
			t.Errorf("NodeByIP(%s) = %s, want none", ip, n.DNSName)
		case want != "" && (!ok || n.DNSName != want):
			t.Errorf("NodeByIP(%s) = %v, %v; want %s", ip, n, ok, want)
		}
	}
}
