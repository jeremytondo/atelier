package tailscale

import (
	"slices"
	"testing"
)

func TestServeArgs(t *testing.T) {
	// The same builder serves both OSes; only the socket's path differs.
	for name, tc := range map[string]struct {
		socket string
		want   []string
	}{
		"linux": {
			socket: "/run/user/1000/atelier/serve.sock",
			want:   []string{"serve", "--bg", "--yes", "--https=8443", "unix:/run/user/1000/atelier/serve.sock"},
		},
		"darwin": {
			socket: "/Users/me/Library/Application Support/Atelier/serve.sock",
			want:   []string{"serve", "--bg", "--yes", "--https=8443", "unix:/Users/me/Library/Application Support/Atelier/serve.sock"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ServeArgs("8443", tc.socket); !slices.Equal(got, tc.want) {
				t.Errorf("ServeArgs = %q, want %q", got, tc.want)
			}
		})
	}
	if got, want := ServeOffArgs("8443"), []string{"serve", "--https=8443", "off"}; !slices.Equal(got, want) {
		t.Errorf("ServeOffArgs = %q, want %q", got, want)
	}
	if got, want := ServeStatusArgs(), []string{"serve", "status", "--json"}; !slices.Equal(got, want) {
		t.Errorf("ServeStatusArgs = %q, want %q", got, want)
	}
}

func TestServeArgsNeverTouchOtherPorts(t *testing.T) {
	for _, args := range [][]string{ServeArgs("8443", "/s.sock"), ServeOffArgs("8443")} {
		for _, arg := range args {
			if arg == "--https=443" || arg == "--https=7297" || arg == "reset" {
				t.Errorf("args %q touch another service's port", args)
			}
		}
	}
}

func TestParseServeConfig(t *testing.T) {
	config, err := ParseServeConfig([]byte(`{
		"TCP": {"443": {"HTTPS": true}, "7297": {"HTTPS": true}, "8443": {"HTTPS": true}},
		"Web": {
			"ws1.example.ts.net:443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3773"}}},
			"ws1.example.ts.net:7297": {"Handlers": {"/": {"Proxy": "unix:/run/user/1000/rex-serve.sock"}}},
			"ws1.example.ts.net:8443": {"Handlers": {"/": {"Proxy": "unix:/run/user/1000/atelier/serve.sock"}}}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	for port, want := range map[string]string{
		"443":  "http://127.0.0.1:3773",
		"7297": "unix:/run/user/1000/rex-serve.sock",
		"8443": "unix:/run/user/1000/atelier/serve.sock",
	} {
		if got, ok := config.Proxy(port); !ok || got != want {
			t.Errorf("Proxy(%s) = %q, %v; want %q", port, got, ok, want)
		}
	}
	if got, ok := config.Proxy("9999"); ok {
		t.Errorf("Proxy(9999) = %q, want none", got)
	}
}

func TestParseServeConfigEmpty(t *testing.T) {
	for _, doc := range []string{"", "{}", "\n"} {
		config, err := ParseServeConfig([]byte(doc))
		if err != nil {
			t.Fatalf("%q: %v", doc, err)
		}
		if got, ok := config.Proxy("8443"); ok {
			t.Errorf("%q: Proxy(8443) = %q, want none", doc, got)
		}
	}
	if _, err := ParseServeConfig([]byte("not json")); err == nil {
		t.Error("ParseServeConfig(not json) succeeded")
	}
}

func TestServeConfigUse(t *testing.T) {
	config, err := ParseServeConfig([]byte(`{
		"TCP": {"8443": {"HTTPS": true}, "7297": {"HTTPS": true}, "22": {"TCPForward": "127.0.0.1:22"}},
		"Web": {
			"ws1.example.ts.net:8443": {"Handlers": {"/": {"Proxy": "unix:/run/user/1000/atelier/serve.sock"}}},
			"ws1.example.ts.net:7297": {"Handlers": {"/": {"Proxy": "unix:/run/user/1000/rex-serve.sock"}, "/docs": {"Text": "hi"}}}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	for port, want := range map[string]string{
		"8443": "/ -> unix:/run/user/1000/atelier/serve.sock",
		"7297": "/ -> unix:/run/user/1000/rex-serve.sock, /docs -> a handler that isn't a proxy",
		"22":   "a TCP or plain HTTP rule",
	} {
		if use := config.Use(port); !use.Served || use.String() != want {
			t.Errorf("Use(%s) = %+v, %q; want %q", port, use, use, want)
		}
	}
	if use := config.Use("443"); use.Served {
		t.Errorf("Use(443) = %+v, want unserved", use)
	}
}
