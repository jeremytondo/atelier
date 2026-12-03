package miseapi

import (
	"slices"
	"testing"
)

func TestResultOf(t *testing.T) {
	before := []Tool{
		{Name: "go", Current: "1.26.7", Latest: "1.27.4"},
		{Name: "node", Current: "26.13.1", Latest: "26.14.0"},
		{Name: "rex", Current: "0.1.0", Latest: "1.0.0"},
		{Name: "uv", Latest: "0.9.0"},               // not installed before
		{Name: "zig", Current: "0.14.0"},            // no latest known
		{Name: "jq", Current: "1.7", Latest: "1.8"}, // uninstalled meanwhile
	}
	after := []Tool{
		{Name: "go", Current: "1.26.7", Latest: "1.27.4"},
		{Name: "jq", Latest: "1.8"},
		{Name: "rex", Current: "0.2.0", Latest: "1.0.0"},
	}
	got := resultOf(before, after).Upgraded
	want := []Upgraded{{Name: "node", From: "26.13.1", To: "26.14.0"}, {Name: "rex", From: "0.1.0", To: "0.2.0"}}
	if !slices.Equal(got, want) {
		t.Errorf("upgraded %+v, want %+v", got, want)
	}
}
