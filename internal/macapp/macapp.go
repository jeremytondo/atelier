// Package macapp talks only to the private helper shipped inside Atelier.app.
// The server exposes just Versions. The native checks and lifecycle controls
// are for the local CLI, including while the server is down.
package macapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

type Build struct {
	Version string `json:"version"`
	Build   string `json:"build"`
	Core    string `json:"core,omitempty" doc:"The independent core release bundled with this build, when known."`
}

func (b Build) String() string {
	s := fmt.Sprintf("%s (%s)", b.Version, b.Build)
	if b.Core != "" {
		s += ", core " + b.Core
	}
	return s
}

type Versions struct {
	State        string `json:"state" doc:"running, not_running or unavailable."`
	Installed    *Build `json:"installed,omitempty"`
	Running      *Build `json:"running,omitempty"`
	Update       string `json:"update,omitempty" doc:"pending, in_progress or stalled when an update is waiting or under way."`
	RestartPhase string `json:"restart_phase,omitempty" doc:"quitting or opening while a restart holds the lock."`
	RestartingAs *Build `json:"restarting_as,omitempty"`
}

type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type Report struct {
	Versions Versions `json:"versions"`
	Checks   []Check  `json:"checks"`
}

type Action struct {
	Outcome string        `json:"outcome"`
	Message string        `json:"message"`
	Code    rpc.ErrorCode `json:"code,omitempty"`
}

// Helper is the absolute path of the companion executable. Never search
// PATH or accept a program or arguments from a caller on the network.
type Helper struct {
	Path string
	// Production helpers are checked against the signing team of the core
	// that started this process, including after a bundle replacement.
	verify func(context.Context) error
}

func Local() Helper {
	if runtime.GOOS != "darwin" {
		return Helper{}
	}
	self, err := os.Executable()
	if err != nil {
		return Helper{}
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	dir := filepath.Dir(self)
	app := filepath.Dir(filepath.Dir(dir))
	if filepath.Ext(app) != ".app" || dir != filepath.Join(app, "Contents", "Helpers") {
		return Helper{}
	}
	path := filepath.Join(dir, "atelier-mac")
	// Capture the team at startup, before the server can outlive an upgrade.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sign := func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "/usr/bin/codesign", args...).CombinedOutput()
	}
	return Helper{Path: path, verify: helperVerifier(ctx, sign, self, path)}
}

// Check the fixed helper identity and Developer ID, as InstalledBuild does
// for automatic updates. Never take the team from the replacement helper.
func helperVerifier(ctx context.Context, sign func(context.Context, ...string) ([]byte, error), self, path string) func(context.Context) error {
	out, err := sign(ctx, "-dv", self)
	match := regexp.MustCompile(`(?m)^TeamIdentifier=([A-Z0-9]{10})$`).FindSubmatch(out)
	if err != nil || match == nil {
		return func(context.Context) error {
			return rpc.NewError(rpc.CodeRefused, "cannot verify the bundled CLI's signing team. Reinstall Atelier.app")
		}
	}
	requirement := fmt.Sprintf(`anchor apple generic and identifier "com.elevenideas.Atelier.cli" and certificate leaf[subject.OU] = "%s" and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists`, match[1])
	return func(ctx context.Context) error {
		if _, err := sign(ctx, "--verify", "--strict", "-R="+requirement, path); err != nil {
			return rpc.NewError(rpc.CodeRefused, "cannot verify the Mac helper's signature. Reinstall Atelier.app")
		}
		return nil
	}
}

func (h Helper) call(ctx context.Context, action string, result any) error {
	if h.Path == "" {
		if runtime.GOOS != "darwin" {
			return rpc.NewError(rpc.CodeNotSupported, "Mac app recovery requires macOS")
		}
		return rpc.NewError(rpc.CodeNotFound, "use the atelier bundled with Atelier.app")
	}
	if h.verify != nil {
		if err := h.verify(ctx); err != nil {
			return err
		}
	}
	cmd := exec.CommandContext(ctx, h.Path, "support", action)
	cmd.WaitDelay = time.Second
	data, err := cmd.Output()
	switch {
	case ctx.Err() != nil:
		return rpc.NewError(rpc.CodeTimeout, "Mac helper did not finish. Check atelier doctor before trying again")
	case errors.Is(err, os.ErrNotExist):
		return rpc.NewError(rpc.CodeNotFound, "missing Mac helper. Reinstall Atelier.app")
	case err != nil || json.Unmarshal(data, result) != nil:
		return rpc.NewError(rpc.CodeUnavailable, "no valid response from the Mac helper. Check the installed Atelier.app build")
	}
	return nil
}

func (h Helper) Report(ctx context.Context) (Report, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var r Report
	if err := h.call(ctx, "report", &r); err != nil {
		return Report{}, err
	}
	if r.Versions.State == "" || len(r.Checks) == 0 {
		return Report{}, rpc.NewError(rpc.CodeUnavailable, "incomplete Mac report. Update Atelier.app")
	}
	return r, nil
}

func (h Helper) Recover(ctx context.Context, action string) (Action, error) {
	// The helper can spend ten minutes waiting for the old process to
	// finish. Do not interrupt it with the CLI's default RPC timeout.
	ctx, cancel := context.WithTimeout(ctx, 11*time.Minute)
	defer cancel()
	var a Action
	if err := h.call(ctx, action, &a); err != nil {
		return Action{}, err
	}
	if a.Code != "" {
		return Action{}, rpc.NewError(a.Code, a.Message)
	}
	if a.Outcome == "" || a.Message == "" || a.Outcome == "failed" {
		return Action{}, rpc.NewError(rpc.CodeUnavailable, "incomplete Mac recovery reply. Check atelier doctor before trying again")
	}
	return a, nil
}

// Capability is independent of mac, which requires a connected provider.
const Capability = "mac_version"

// Register offers only the builds, even when the app cannot register mac.*.
// A fixed read-only method keeps private doctor evidence and control off RPC.
func (h Helper) Register(srv *server.Server) {
	srv.AddCapability(Capability, func(context.Context) bool { return h.Path != "" })
	versions := sharedVersions(srv.Context(), h.Report)
	rpc.Register(srv.Registry(), rpc.Spec{
		Capability: Capability,
		Name:       "host.mac_version",
		Summary:    "Read the installed and running Atelier.app builds and pending update or restart on a Mac.",
		Examples:   []rpc.Example{{Title: "Check Mac builds", Params: struct{}{}}},
		Safety:     rpc.ReadOnly,
	}, func(ctx context.Context, _ struct{}) (Versions, error) {
		return versions(ctx)
	})
}

// Share the signature check and helper process only while a read is in
// flight. A caller can leave without canceling another caller's read.
// The next read after a restart must see the replacement immediately.
func sharedVersions(life context.Context, report func(context.Context) (Report, error)) func(context.Context) (Versions, error) {
	type read struct {
		done     chan struct{}
		versions Versions
		err      error
	}
	var mu sync.Mutex
	var active *read
	return func(ctx context.Context) (Versions, error) {
		mu.Lock()
		r := active
		if r == nil {
			r = &read{done: make(chan struct{})}
			active = r
			go func() {
				result, err := report(life)
				r.versions, r.err = result.Versions, err
				mu.Lock()
				active = nil
				close(r.done)
				mu.Unlock()
			}()
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
			return Versions{}, ctx.Err()
		case <-r.done:
			return r.versions, r.err
		}
	}
}
