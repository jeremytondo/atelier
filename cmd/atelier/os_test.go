package main

import (
	"bufio"
	"strings"
	"testing"
)

func TestOSReboot(t *testing.T) {
	for name, tt := range map[string]struct {
		reboot      bool
		interactive bool
		answer      string
		want        bool
		asks        bool
	}{
		"--reboot doesn't ask":        {reboot: true, interactive: true, want: true},
		"--reboot without a terminal": {reboot: true, want: true},
		"no terminal never reboots":   {answer: "y\n"},
		"yes":                         {interactive: true, answer: "y\n", want: true, asks: true},
		"yes in full":                 {interactive: true, answer: " Yes \n", want: true, asks: true},
		"no":                          {interactive: true, answer: "n\n", asks: true},
		"just enter means no":         {interactive: true, answer: "\n", asks: true},
		"the end of input means no":   {interactive: true, asks: true},
		"anything else means no":      {interactive: true, answer: "sure\n", asks: true},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			ui := &osUI{in: bufio.NewReader(strings.NewReader(tt.answer)), out: &out, reboot: tt.reboot, interactive: tt.interactive}
			if got := ui.Reboot("v0.2.2"); got != tt.want {
				t.Errorf("Reboot() = %v, want %v", got, tt.want)
			}
			if asked := out.String() == "Reboot into v0.2.2 now? [y/N] "; asked != tt.asks {
				t.Errorf("printed %q, want asking %v", out.String(), tt.asks)
			}
		})
	}
}

func TestOSChannelRefusesUnknown(t *testing.T) {
	saved := atelierLinux
	t.Cleanup(func() { atelierLinux = saved })
	atelierLinux = func() (string, bool) { return "v0.2.1", true }

	stdout, stderr, code := cli(t, "", "os", "channel", "stabel")
	want := `atelier: bad_request: unknown channel "stabel": use stable, dev or a release such as v0.2.1` + "\n"
	if code != 2 || stdout != "" || stderr != want {
		t.Errorf("os channel stabel: exit %d, printed %q and %q; want 2 and only %q, since bootc never runs", code, stdout, stderr, want)
	}
}
