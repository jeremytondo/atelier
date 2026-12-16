package main

import (
	"strings"
	"testing"
)

// TestDoctorRejectsRemote: doctor checks this machine only.
func TestDoctorRejectsRemote(t *testing.T) {
	if _, stderr, code := cli(t, "", "doctor", "--endpoint", "ws1"); code != 2 || !strings.Contains(stderr, "works on this machine only") {
		t.Errorf("doctor -S: exit %d: %s", code, stderr)
	}
}
