package miseapi

import (
	"slices"
	"testing"

	"github.com/jeremytondo/atelier/internal/integrations/mise"
)

func TestCompareInstalledVersions(t *testing.T) {
	before := Status{Tools: []mise.Version{
		{Name: "node", Current: "20.0", Requested: "20"},
		{Name: "go", Current: "1.26", Requested: "latest"},
		{Name: "uv", Requested: "latest"},
		{Name: "jq", Current: "1.7", Requested: "latest"},
	}, Outdated: []Tool{{Name: "node", Latest: "24.1"}}}
	after := Status{Tools: []mise.Version{
		{Name: "node", Current: "24.0", Requested: "24"},
		before.Tools[1],
		{Name: "uv", Current: "0.9", Requested: "latest"},
	}}
	got := compare(before, after, nil)
	want := []Upgraded{
		{Name: "node", From: "20.0", To: "24.0", RequestedBefore: "20", RequestedAfter: "24"},
		{Name: "uv", To: "0.9", RequestedBefore: "latest", RequestedAfter: "latest"},
	}
	if !slices.Equal(got.Upgraded, want) || !slices.Equal(got.Unchanged, before.Tools[1:2]) ||
		!slices.Equal(got.Unverified, before.Tools[3:]) || got.VerificationError == "" || got.Outdated != nil {
		t.Fatalf("comparison %+v", got)
	}
}
