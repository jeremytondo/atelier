package gh

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseScopes(t *testing.T) {
	for name, tt := range map[string]struct {
		out    string
		scopes []string
		ok     bool
	}{
		"an OAuth token": {
			"HTTP/2.0 200 OK\r\nContent-Type: application/json\r\nX-Oauth-Scopes: gist, read:org, repo, workflow\r\n\r\n{\"login\":\"octo\"}",
			[]string{"gist", "read:org", "repo", "workflow"}, true,
		},
		"no scopes": {"HTTP/2.0 200 OK\nX-OAuth-Scopes: \n\n{}", nil, true},
		// A fine-grained token has no scopes to check.
		"no header":      {"HTTP/2.0 200 OK\nContent-Type: application/json\n\n{}", nil, false},
		"embedded space": {"X-OAuth-Scopes: repo, user write:packages", nil, false},
		"embedded tab":   {"X-OAuth-Scopes: repo, user\twrite:packages", nil, false},
		"empty item":     {"X-OAuth-Scopes: repo,,gist", nil, false},
		"repeated":       {"X-OAuth-Scopes: repo\nX-OAuth-Scopes: gist", nil, false},
		"continued":      {"X-OAuth-Scopes: repo\n write:packages", nil, false},
		// Only headers count, not the body.
		"in the body": {"HTTP/2.0 200 OK\n\nX-OAuth-Scopes: repo", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			scopes, ok := ParseScopes(tt.out)
			if !slices.Equal(scopes, tt.scopes) || ok != tt.ok {
				t.Errorf("ParseScopes() = %q, %v; want %q, %v", scopes, ok, tt.scopes, tt.ok)
			}
		})
	}
}

func TestTokenFailureDiscardsDiagnostics(t *testing.T) {
	home := t.TempDir()
	g := GH{Dir: home, Path: filepath.Join(home, "gh")}
	if err := os.WriteFile(g.Path, []byte("#!/bin/sh\necho private-token\necho private-debug >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	token, err := g.Token(t.Context())
	if token != "" || err == nil || strings.Contains(err.Error(), "private-") {
		t.Fatal("failed token lookup exposed output or returned no error")
	}
}
