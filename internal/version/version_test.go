package version

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	const sha = "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90"
	// What `go install github.com/jeremytondo/atelier/cmd/atelier@v0.1.0`
	// embeds: a release-shaped module version with no stamp.
	goInstall := &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}
	vcs := &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: sha},
		{Key: "vcs.modified", Value: "false"},
	}}
	dirty := &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: sha},
		{Key: "vcs.modified", Value: "true"},
	}}
	dirtyNoRev := &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "vcs.modified", Value: "true"},
	}}
	for name, tt := range map[string]struct {
		stamped string
		info    *debug.BuildInfo
		ok      bool
		want    Info
	}{
		"stamped release with clean vcs": {"v0.1.0", vcs, true, Info{Version: "v0.1.0", Commit: sha, Dirty: false}},
		"stamped release with dirty vcs": {"v0.1.0", dirty, true, Info{Version: "v0.1.0", Commit: sha, Dirty: true}},
		"stamped release without vcs":    {"v0.1.0", goInstall, true, Info{Version: "v0.1.0", Commit: "", Dirty: false}},
		"stamped release no build info":  {"v0.1.0", nil, false, Info{Version: "v0.1.0", Commit: "", Dirty: false}},
		"go install is not stamp":        {"", goInstall, true, Info{Version: "devel", Commit: "", Dirty: false}},
		"vcs build":                      {"", vcs, true, Info{Version: "devel-" + sha, Commit: sha, Dirty: false}},
		"dirty vcs build":                {"", dirty, true, Info{Version: "devel-" + sha + "-dirty", Commit: sha, Dirty: true}},
		"dirty without revision":         {"", dirtyNoRev, true, Info{Version: "devel", Commit: "", Dirty: false}},
		"no build info":                  {"", nil, false, Info{Version: "unknown", Commit: "", Dirty: false}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := resolve(tt.stamped, tt.info, tt.ok); got != tt.want {
				t.Errorf("resolve() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
