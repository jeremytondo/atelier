package main

import (
	"context"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/version"
)

func TestVersion(t *testing.T) {
	const sha = "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90"
	savedBuild, savedImage := buildInfo, atelierLinux
	t.Cleanup(func() { buildInfo, atelierLinux = savedBuild, savedImage })

	for name, tt := range map[string]struct {
		info  version.Info
		image string
		ok    bool
		want  string
	}{
		"stamped clean on Atelier OS": {
			info:  version.Info{Version: "v1.2.3", Commit: sha, Dirty: false},
			image: "v0.2.1",
			ok:    true,
			want:  "Atelier Core  v1.2.3\nCommit        " + sha + "\nAtelier OS    v0.2.1\n",
		},
		"stamped dirty elsewhere": {
			info: version.Info{Version: "v1.2.3", Commit: sha, Dirty: true},
			want: "Atelier Core  v1.2.3\nCommit        " + sha + " (dirty)\n",
		},
		"stamped no vcs on Atelier OS": {
			info:  version.Info{Version: "v1.2.3"},
			image: "v0.2.1",
			ok:    true,
			want:  "Atelier Core  v1.2.3\nAtelier OS    v0.2.1\n",
		},
		"stamped no vcs elsewhere": {
			info: version.Info{Version: "v1.2.3"},
			want: "Atelier Core  v1.2.3\n",
		},
		"devel dirty elsewhere": {
			info: version.Info{Version: "devel-" + sha + "-dirty", Commit: sha, Dirty: true},
			want: "Atelier Core  devel-" + sha + "-dirty\nCommit        " + sha + " (dirty)\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			buildInfo = func() version.Info { return tt.info }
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
