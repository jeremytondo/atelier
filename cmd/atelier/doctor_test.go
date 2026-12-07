package main

import (
	"strings"
	"testing"
)

// TestDoctorRejectsHost: doctor checks this machine only.
func TestDoctorRejectsHost(t *testing.T) {
	if _, stderr, code := cli(t, "", "doctor", "-H", "ws1"); code != 2 || !strings.Contains(stderr, "-H/--host doesn't apply") {
		t.Errorf("doctor -H: exit %d: %s", code, stderr)
	}
}
