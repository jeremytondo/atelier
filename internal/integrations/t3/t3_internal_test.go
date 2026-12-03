package t3

import "testing"

func TestParseOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"http://127.0.0.1:3773":  "http://127.0.0.1:3773",
		"http://127.0.0.1:3773/": "http://127.0.0.1:3773",
		"http://localhost:3773":  "http://localhost:3773",
		"http://[::1]:3773":      "http://[::1]:3773",
		"https://127.0.0.2":      "https://127.0.0.2",
	} {
		got, err := parseOrigin(raw)
		if err != nil || got.String() != want {
			t.Errorf("parseOrigin(%q) = %v, %v, want %s", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"",
		"127.0.0.1:3773",
		"ftp://127.0.0.1",
		"http:127.0.0.1",
		"http://user:pw@127.0.0.1:3773",
		"http://127.0.0.1:3773/mcp",
		"http://127.0.0.1:3773?x=1",
		"http://127.0.0.1:3773/?",
		"http://127.0.0.1:3773#x",
		"http://10.0.0.5:3773",
		"https://ws1.tail1234.ts.net",
		"http://localhost.example.com",
		"http://0.0.0.0:3773",
	} {
		if got, err := parseOrigin(raw); err == nil {
			t.Errorf("parseOrigin(%q) = %v, want an error", raw, got)
		}
	}
}
