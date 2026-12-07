package main

import (
	"context"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/version"
)

func TestVersion(t *testing.T) {
	savedVersion, savedImage := version.Version, atelierLinux
	t.Cleanup(func() { version.Version, atelierLinux = savedVersion, savedImage })
	version.Version = "v1.2.3"

	for name, tt := range map[string]struct {
		image string
		ok    bool
		want  string
	}{
		"on Atelier OS": {"v0.2.1", true, "Atelier Core  v1.2.3\nAtelier OS    v0.2.1\n"},
		"elsewhere":     {"", false, "Atelier Core  v1.2.3\n"},
	} {
		t.Run(name, func(t *testing.T) {
			atelierLinux = func() (string, bool) { return tt.image, tt.ok }
			var stdout, stderr strings.Builder
			if err := run(context.Background(), []string{"version"}, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			if got := stdout.String(); got != tt.want {
				t.Errorf("version printed %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBig(t *testing.T) {
	want := []string{
		"   ███  ████        ",
		"  █   █ █   █       ",
		"  █████ ████   ███  ",
		"  █   █ █   █       ",
		"  █   █ ████        ",
	}
	if diff := cmp.Diff(want, strings.Split(strings.TrimSuffix(big("AB-"), "\n"), "\n")); diff != "" {
		t.Errorf("big (-want +got):\n%s", diff)
	}
}
