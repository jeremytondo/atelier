package miseapi

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestFindIsKeptForAWhile(t *testing.T) {
	finds := 0
	s := &service{find: func() (string, error) {
		finds++
		return "", errors.New("no mise here")
	}}
	for range 3 {
		if _, err := s.mise(); rpc.AsError(err).Data.Code != rpc.CodeUnavailable {
			t.Fatalf("mise() = %v, want unavailable", err)
		}
	}
	if finds != 1 {
		t.Errorf("found mise %d times, want once", finds)
	}
	// Once findTTL has passed, mise installed meanwhile is found.
	s.found = s.found.Add(-findTTL)
	s.find = func() (string, error) { return "/bin/mise", nil }
	if path, err := s.mise(); path != "/bin/mise" || err != nil {
		t.Errorf("mise() = %q, %v, want it found again", path, err)
	}
}

// TestOutputTimesOut reports a read that runs past its deadline as a
// timeout, not an internal error.
func TestOutputTimesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := runner{}.Output(ctx, "sleep", "10")
	if !errors.Is(err, context.DeadlineExceeded) || rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("Output past its deadline = %v, want a timeout", err)
	}
}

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
