package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Runner runs the programs the package drives.
type Runner interface {
	// Output runs a program and returns what it prints, trimmed. A failure
	// names the program and carries its stderr.
	Output(ctx context.Context, name string, args ...string) (string, error)
	// Run runs a program with its output going to stdout and stderr.
	Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error
}

// ExecRunner runs programs for real, through the command package. The
// system's service tools, systemctl, journalctl, launchctl and tail, run
// from their fixed system locations, never from PATH; see Program.
type ExecRunner struct{}

func (ExecRunner) Output(ctx context.Context, name string, args ...string) (string, error) {
	return command.Output(ctx, Program(name), args...)
}

func (ExecRunner) Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
	return command.Streams{Stdout: stdout, Stderr: stderr}.Run(ctx, Program(name), args...)
}

// systemPrograms are the system tools ExecRunner runs from fixed system
// locations, each from the first of its directories that has it.
var systemPrograms = map[string][]string{
	"systemctl":  {"/usr/bin", "/bin"},
	"journalctl": {"/usr/bin", "/bin"},
	"launchctl":  {"/bin"},
	"tail":       {"/usr/bin", "/bin"},
}

// Program is the path ExecRunner runs name from: a system tool's fixed
// location, the first directory's when none has it, so a missing tool fails
// rather than being looked up on PATH; tailscale as tailscale.Command finds
// it, which on a Mac with Tailscale's app is the app's own; any other name
// is left as is.
func Program(name string) string {
	if name == "tailscale" {
		return tailscale.Command()
	}
	dirs, ok := systemPrograms[name]
	if !ok {
		return name
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return filepath.Join(dirs[0], name)
}

// UnitState is a service's state in its manager.
type UnitState struct {
	// State is systemd's ActiveState (active, inactive, failed, ...), or its
	// LoadState when the unit isn't loaded (not-found, masked, error, ...);
	// or launchd's state (running, waiting, ...), or not_loaded.
	State string
	// Detail is systemd's SubState and whether the unit is enabled, or
	// launchd's pid.
	Detail string
	// PID is the service's main process, or 0 when it has none.
	PID int
	// Since is when systemd last saw the unit become active, or zero when
	// it hasn't, or launchd, which doesn't say.
	Since time.Time
	// Definition is the plist launchd loaded the service from, as its print
	// names it; empty for systemd.
	Definition string
}

// Running reports whether the service runs: systemd's active, or launchd's
// running.
func (u UnitState) Running() bool { return u.State == "active" || u.State == "running" }

// Controller drives one user service in its platform's service manager:
// Systemd on Linux, Launchd on macOS.
type Controller interface {
	State(ctx context.Context) (UnitState, error)
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Restart(ctx context.Context) error
	// Logs writes the last lines of the service's log, then, if follow is
	// set, new ones as they come.
	Logs(ctx context.Context, stdout, stderr io.Writer, lines int, follow bool) error
	// Install writes the service's definition and (re)loads it, so it runs
	// now and at every login.
	Install(ctx context.Context, definition []byte) error
	// Enable has the installed service run at every login, and starts it
	// if it isn't running, leaving a running one alone.
	Enable(ctx context.Context) error
	// Uninstall stops the service, keeps it from starting at login, and
	// removes its definition.
	Uninstall(ctx context.Context) error
}

// Systemd drives a systemd user unit.
type Systemd struct {
	// Unit is the unit's name, such as atelier.service.
	Unit string
	// Path is the unit file's.
	Path string
	// NoBlock makes Restart return once systemd has queued the restart,
	// not once it's done: a service restarting itself is stopped before
	// then.
	NoBlock bool
	Runner  Runner
}

func (s Systemd) State(ctx context.Context) (UnitState, error) {
	out, err := s.Runner.Output(ctx, "systemctl", "--user", "show", "--timestamp=utc", s.Unit, "--property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp")
	if err != nil {
		return UnitState{}, systemdHint(ctx, err)
	}
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[key] = value
		}
	}
	state := UnitState{State: props["ActiveState"]}
	if load := props["LoadState"]; load != "" && load != "loaded" {
		state.State = load
	}
	if state.State == "" {
		state.State = "unknown"
	}
	var detail []string
	if sub := props["SubState"]; sub != "" && sub != state.State {
		detail = append(detail, sub)
	}
	if file := props["UnitFileState"]; file != "" {
		detail = append(detail, file)
	}
	state.Detail = strings.Join(detail, ", ")
	state.PID, _ = strconv.Atoi(props["MainPID"])
	state.Since = systemdTime(props["ActiveEnterTimestamp"])
	return state, nil
}

// systemdTime parses a timestamp systemctl show --timestamp=utc prints,
// such as "Sun 2026-11-29 12:55:24 UTC". It's zero when there's none ("" or
// "n/a"), or it can't be read.
func systemdTime(s string) time.Time {
	t, err := time.ParseInLocation("Mon 2006-01-02 15:04:05 UTC", s, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s Systemd) Start(ctx context.Context) error { return s.systemctl(ctx, "start", s.Unit) }
func (s Systemd) Enable(ctx context.Context) error {
	return s.systemctl(ctx, "enable", "--now", s.Unit)
}
func (s Systemd) Stop(ctx context.Context) error { return s.systemctl(ctx, "stop", s.Unit) }
func (s Systemd) Restart(ctx context.Context) error {
	if s.NoBlock {
		return s.systemctl(ctx, "--no-block", "restart", s.Unit)
	}
	return s.systemctl(ctx, "restart", s.Unit)
}

func (s Systemd) Logs(ctx context.Context, stdout, stderr io.Writer, lines int, follow bool) error {
	args := []string{"--user", "--unit", s.Unit, "--no-pager", "--lines", strconv.Itoa(lines)}
	if follow {
		args = append(args, "--follow")
	}
	if err := s.Runner.Run(ctx, stdout, stderr, "journalctl", args...); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return rpc.Errorf(rpc.CodeUnavailable, "%v; %s", err, userManagerHint)
	}
	return nil
}

func (s Systemd) Install(ctx context.Context, definition []byte) error {
	if err := writeFile(s.Path, definition); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", s.Unit}, {"restart", s.Unit}} {
		if err := s.systemctl(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s Systemd) Uninstall(ctx context.Context) error {
	if err := s.systemctl(ctx, "disable", "--now", s.Unit); err != nil {
		return err
	}
	if err := os.Remove(s.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.systemctl(ctx, "daemon-reload")
}

func (s Systemd) systemctl(ctx context.Context, args ...string) error {
	if _, err := s.Runner.Output(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil {
		return systemdHint(ctx, err)
	}
	return nil
}

const userManagerHint = "systemd's user manager isn't reachable: run this in a login session for the user (a headless host also needs `loginctl enable-linger $USER` once, so the server runs without one)"

// systemdHint explains a systemctl failure: ctx's error, if ctx ended it.
func systemdHint(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	msg := err.Error()
	if strings.Contains(msg, "Failed to connect to") || strings.Contains(msg, "DBUS_SESSION_BUS_ADDRESS") || strings.Contains(msg, "XDG_RUNTIME_DIR") {
		msg += "; " + userManagerHint
	}
	return rpc.NewError(rpc.CodeUnavailable, msg)
}

// Launchd drives a launchd LaunchAgent in the user's gui domain.
type Launchd struct {
	// Label is the agent's label, such as dev.atelier.server.
	Label string
	// Path is the agent's plist.
	Path string
	// LogPath is where the plist sends the service's output.
	LogPath string
	// UID is the user's ID, which names their gui domain.
	UID    int
	Runner Runner
	// Shared means another plist may have the same label, as Atelier.app's
	// agent does; then Uninstall stops only a service loaded from Path.
	Shared bool
}

// launchd's bootout returns before the service is gone, and bootstrapping it
// again before then fails; Install waits for it this long, checking this
// often.
var (
	unloadTimeout = 5 * time.Second
	unloadPoll    = 100 * time.Millisecond
)

func (l Launchd) domain() string  { return "gui/" + strconv.Itoa(l.UID) }
func (l Launchd) service() string { return l.domain() + "/" + l.Label }

func (l Launchd) State(ctx context.Context) (UnitState, error) {
	out, err := l.Runner.Output(ctx, "launchctl", "print", l.service())
	if notFound(err) {
		return UnitState{State: "not_loaded"}, nil
	}
	if err != nil {
		return UnitState{}, launchdError(ctx, err)
	}
	// Read only the service's own keys: nested dictionaries, such as its
	// coalitions, have their own state.
	state := UnitState{State: "unknown"}
	depth := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "}" {
			depth--
			continue
		}
		if key, value, ok := strings.Cut(line, " = "); ok && depth == 1 {
			switch key {
			case "state":
				state.State = value
			case "pid":
				state.Detail = "pid " + value
				state.PID, _ = strconv.Atoi(value)
			case "path":
				state.Definition = value
			}
		}
		if strings.HasSuffix(line, "{") {
			depth++
		}
	}
	return state, nil
}

func (l Launchd) Start(ctx context.Context) error {
	loaded, err := l.loaded(ctx)
	if err != nil {
		return err
	}
	if loaded {
		return l.launchctl(ctx, "kickstart", l.service())
	}
	return l.launchctl(ctx, "bootstrap", l.domain(), l.Path)
}

// Enable clears any `launchctl disable`, then starts the agent: kickstart,
// without -k, leaves a running one alone.
func (l Launchd) Enable(ctx context.Context) error {
	if err := l.launchctl(ctx, "enable", l.service()); err != nil {
		return err
	}
	return l.Start(ctx)
}

func (l Launchd) Stop(ctx context.Context) error {
	loaded, err := l.loaded(ctx)
	if err != nil || !loaded {
		return err
	}
	return l.launchctl(ctx, "bootout", l.service())
}

func (l Launchd) Restart(ctx context.Context) error {
	loaded, err := l.loaded(ctx)
	if err != nil {
		return err
	}
	if loaded {
		return l.launchctl(ctx, "kickstart", "-k", l.service())
	}
	return l.launchctl(ctx, "bootstrap", l.domain(), l.Path)
}

func (l Launchd) Logs(ctx context.Context, stdout, stderr io.Writer, lines int, follow bool) error {
	return TailLog(ctx, l.Runner, l.LogPath, stdout, stderr, lines, follow)
}

// TailLog writes the last `lines` lines of the log file at path, then, if
// follow is set, new ones as they come, with tail. Its error is not_found
// when there's no file at path.
func TailLog(ctx context.Context, r Runner, path string, stdout, stderr io.Writer, lines int, follow bool) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return rpc.Errorf(rpc.CodeNotFound, "there's no log at %s yet; the service hasn't run since it was installed", path)
	}
	args := []string{"-n", strconv.Itoa(lines)}
	if follow {
		// -F keeps following across log rotation.
		args = append(args, "-F")
	}
	if err := r.Run(ctx, stdout, stderr, "tail", append(args, "--", path)...); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return rpc.NewError(rpc.CodeUnavailable, err.Error())
	}
	return nil
}

func (l Launchd) Install(ctx context.Context, definition []byte) error {
	if err := os.MkdirAll(filepath.Dir(l.LogPath), 0o755); err != nil {
		return err
	}
	// Unload an earlier install, so the new definition takes effect.
	loaded, err := l.loaded(ctx)
	if err != nil {
		return err
	}
	if loaded {
		if err := l.launchctl(ctx, "bootout", l.service()); err != nil {
			return err
		}
		if err := l.waitUnloaded(ctx); err != nil {
			return err
		}
	}
	if err := writeFile(l.Path, definition); err != nil {
		return err
	}
	// Clear any `launchctl disable`, which would keep it from loading.
	if err := l.launchctl(ctx, "enable", l.service()); err != nil {
		return err
	}
	return l.launchctl(ctx, "bootstrap", l.domain(), l.Path)
}

// Uninstall stops the service and removes Path. When the label is Shared,
// it stops the service only when launchd loaded it from Path itself: another
// plist with the label, such as Atelier.app's agent, isn't this one's to stop.
func (l Launchd) Uninstall(ctx context.Context) error {
	if !l.Shared {
		if err := l.Stop(ctx); err != nil {
			return err
		}
	} else {
		state, err := l.State(ctx)
		if err != nil {
			return err
		}
		if filepath.IsAbs(l.Path) && state.Definition == l.Path {
			if err := l.launchctl(ctx, "bootout", l.service()); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(l.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// waitUnloaded waits until launchd no longer has the service.
func (l Launchd) waitUnloaded(ctx context.Context) error {
	deadline := time.Now().Add(unloadTimeout)
	for {
		loaded, err := l.loaded(ctx)
		if err != nil || !loaded {
			return err
		}
		if time.Now().After(deadline) {
			return rpc.Errorf(rpc.CodeUnavailable, "launchd still had %s %s after `launchctl bootout`; check `launchctl print %s`, then try again", l.service(), unloadTimeout, l.service())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(unloadPoll):
		}
	}
}

// loaded reports whether launchd has the service loaded.
func (l Launchd) loaded(ctx context.Context) (bool, error) {
	_, err := l.Runner.Output(ctx, "launchctl", "print", l.service())
	switch {
	case err == nil:
		return true, nil
	case notFound(err):
		return false, nil
	}
	return false, launchdError(ctx, err)
}

// notFound reports whether launchctl failed because it has no such service.
func notFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Could not find service")
}

func (l Launchd) launchctl(ctx context.Context, args ...string) error {
	if _, err := l.Runner.Output(ctx, "launchctl", args...); err != nil {
		return launchdError(ctx, err)
	}
	return nil
}

// launchdError is a launchctl failure: ctx's error, if ctx ended it.
func launchdError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return rpc.NewError(rpc.CodeUnavailable, err.Error())
}

// writeFile writes data to path, creating its directory, and replaces any
// file there atomically.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
