package t3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// T3 Code installs its own service, a systemd user unit or a launchd agent,
// and says how it stands with `t3 service status`. That has no JSON form, so
// its lines are read:
//
//	Status: installed · t3@0.1.14-nightly.20261203.5664
//	Status: not installed
//	Status: needs an update or repair
//	Next: Run `/home/me/.t3/runtime/versions/0.1.14/t3 service install` to repair it.
//
// A service that needs repair launches a build other than the one T3 runs
// now, as after T3 updated itself; `t3 service install`, run from the build
// the Next line names, points the service at that build and restarts T3's
// server.

// The verdicts of `t3 service status`.
const (
	ServiceInstalled    = "installed"
	ServiceNotInstalled = "not_installed"
	ServiceNeedsRepair  = "needs_repair"
	// ServiceUnknown is any answer Atelier doesn't read, or none.
	ServiceUnknown = "unknown"
)

// ServiceStatus is what `t3 service status` says.
type ServiceStatus struct {
	// Verdict is ServiceInstalled, ServiceNotInstalled, ServiceNeedsRepair
	// or ServiceUnknown.
	Verdict string
	// Version is the version an installed service runs, from its
	// t3@<version>.
	Version string
	// Next is the program the Next line says to run `service install` with,
	// as T3 printed it: it's checked before it's run; see RepairBinary.
	Next string
	// Line is the Status line, as T3 printed it.
	Line string
}

var (
	statusLine = regexp.MustCompile(`^Status:\s*(.*)$`)
	t3Version  = regexp.MustCompile(`\bt3@(\S+)`)
	nextLine   = regexp.MustCompile("^Next:.*`(.+?) service install`")
)

// ParseServiceStatus reads `t3 service status`'s output.
func ParseServiceStatus(out string) ServiceStatus {
	st := ServiceStatus{Verdict: ServiceUnknown}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if m := nextLine.FindStringSubmatch(line); m != nil {
			st.Next = m[1]
			continue
		}
		m := statusLine.FindStringSubmatch(line)
		if m == nil || st.Line != "" {
			continue
		}
		st.Line = line
		status := strings.ToLower(m[1])
		switch {
		case strings.HasPrefix(status, "not installed"):
			st.Verdict = ServiceNotInstalled
		case strings.Contains(status, "repair"):
			st.Verdict = ServiceNeedsRepair
		case strings.HasPrefix(status, "installed"):
			st.Verdict = ServiceInstalled
			if v := t3Version.FindStringSubmatch(m[1]); v != nil {
				st.Version = v[1]
			}
		}
	}
	return st
}

// Launcher is the t3 command T3 Code installs for the user, in
// ~/.local/bin: the one Atelier asks `service status`, and the fallback
// that repairs the service when the Next line names nothing Atelier runs.
func Launcher(home string) string {
	if !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".local", "bin", "t3")
}

// Executable reports whether path is, or links to, a regular file anyone
// may run.
func Executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// statusTimeout bounds `t3 service status`.
const statusTimeout = 30 * time.Second

// ReadServiceStatus runs `<launcher> service status` and reads what it
// says. T3 may exit non-zero for a service that needs repair, so its output
// is read whatever its exit status; it fails only when there's no launcher,
// or nothing it printed says how the service stands.
func ReadServiceStatus(ctx context.Context, launcher string) (ServiceStatus, error) {
	if launcher == "" || !Executable(launcher) {
		return ServiceStatus{Verdict: ServiceUnknown}, fmt.Errorf("%w: no t3 at %s", ErrNotInstalled, launcher)
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, launcher, "service", "status")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	st := ParseServiceStatus(out.String())
	if st.Line != "" {
		return st, nil
	}
	if err == nil {
		err = errors.New("it printed no Status line")
	}
	if detail := strings.TrimSpace(out.String()); detail != "" && ctx.Err() == nil {
		line, _, _ := strings.Cut(detail, "\n")
		err = fmt.Errorf("%w: %s", err, line)
	}
	return st, fmt.Errorf("t3 service status: %w", err)
}

// RepairBinary is the t3 that repairs the service, as the dotfiles'
// workstation hook chooses it: the build the Next line names, only when
// it's an executable t3 directly under t3Home/runtime/versions/<version>/,
// else the launcher in ~/.local/bin. Anything else the Next line names is
// never run, so a status line can't make Atelier run an arbitrary program.
// Both the build and runtime/versions are compared with their symlinks
// resolved, so a home reached through a link (/home to /var/home) still
// matches, and a t3 that links out of runtime/versions doesn't; the build
// is returned resolved, so what was checked is what runs. It reports why it
// ignored the Next line, if it did.
func RepairBinary(t3Home, home, next string) (path, ignored string, err error) {
	if next != "" {
		build, why := runtimeBuild(t3Home, next)
		if why == "" {
			return build, "", nil
		}
		ignored = fmt.Sprintf("T3 named %s, which isn't run: %s", next, why)
	}
	launcher := Launcher(home)
	if launcher == "" || !Executable(launcher) {
		return "", ignored, fmt.Errorf("%w: no executable t3 at %s to repair the service with", ErrNotInstalled, launcher)
	}
	return launcher, ignored, nil
}

// runtimeBuild resolves path to an executable
// t3Home/runtime/versions/<version>/t3, or says why it isn't one.
func runtimeBuild(t3Home, path string) (build, why string) {
	versions := filepath.Join(t3Home, "runtime", "versions")
	if t3Home == "" || !filepath.IsAbs(t3Home) {
		return "", "T3 Code's data directory isn't known"
	}
	if !filepath.IsAbs(path) {
		return "", "it isn't an absolute path"
	}
	realVersions, err := filepath.EvalSymlinks(versions)
	if err != nil {
		return "", fmt.Sprintf("%s can't be read: %v", versions, err)
	}
	build, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Sprintf("it can't be read: %v", err)
	}
	switch {
	case filepath.Base(build) != "t3" || filepath.Dir(filepath.Dir(build)) != realVersions:
		return "", "it isn't a t3 in " + filepath.Join(versions, "<version>")
	case !Executable(build):
		return "", "it isn't an executable file"
	}
	return build, ""
}
