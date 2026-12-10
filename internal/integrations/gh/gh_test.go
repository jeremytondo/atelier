package gh

import (
	"slices"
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
		"no header": {"HTTP/2.0 200 OK\nContent-Type: application/json\n\n{}", nil, false},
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
