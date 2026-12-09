// Package version resolves the binary's build identity.
//
// Version is stamped by the Core release workflow with `-ldflags -X`, so only
// released binaries report a vX.Y.Z version. Every other build, including
// `go install ...@vX.Y.Z`, whose build info carries the module version,
// reports a devel identity instead.
package version

import "runtime/debug"

// Version is the release stamped at build time. It's empty in every build the
// release workflow didn't make.
var Version string

// Info is the binary's build identity: release/devel version, embedded VCS
// commit (full 40-character SHA), and whether the working tree was dirty.
type Info struct {
	Version string
	Commit  string
	Dirty   bool
}

// Current returns the binary's version, embedded VCS commit, and dirty state.
func Current() Info {
	info, ok := debug.ReadBuildInfo()
	return resolve(Version, info, ok)
}

// String returns the build identity `atelier version` prints.
func String() string {
	return Current().Version
}

// resolve extracts VCS commit and dirty state whenever Go embedded them, even
// on a stamped release. For Version, it prefers the release stamp, then VCS
// metadata (devel-<sha>, devel-<sha>-dirty), then devel or unknown.
// info.Main.Version is ignored on purpose, so a build the workflow didn't make
// never looks like a release.
func resolve(stamped string, info *debug.BuildInfo, ok bool) Info {
	var commit string
	var dirty bool
	if ok && info != nil {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				commit = setting.Value
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
	}
	if commit == "" {
		dirty = false
	}

	var ver string
	switch {
	case stamped != "":
		ver = stamped
	case !ok || info == nil:
		ver = "unknown"
	case commit == "":
		ver = "devel"
	case dirty:
		ver = "devel-" + commit + "-dirty"
	default:
		ver = "devel-" + commit
	}
	return Info{
		Version: ver,
		Commit:  commit,
		Dirty:   dirty,
	}
}
