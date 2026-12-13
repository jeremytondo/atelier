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

// Helper runs a fixed companion. Local binds Run to the verified launcher.
// A path alone never authorizes execution.
type Helper struct {
	Path string
	Run  func(context.Context, string) ([]byte, error)
}

func (h Helper) call(ctx context.Context, action string, result any) error {
	if h.Path == "" {
		if runtime.GOOS != "darwin" {
			return rpc.NewError(rpc.CodeNotSupported, "Mac app recovery requires macOS")
		}
		return rpc.NewError(rpc.CodeNotFound, "use the atelier bundled with Atelier.app")
	}
	if h.Run == nil {
		return rpc.NewError(rpc.CodeRefused, "cannot verify the Mac helper")
	}
	data, err := h.Run(ctx, action)
	var problem *rpc.Error
	switch {
	case ctx.Err() != nil:
		return rpc.NewError(rpc.CodeTimeout, "Mac helper did not finish. Check atelier doctor before trying again")
	case errors.As(err, &problem):
		return problem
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
				defer func() {
					if recover() != nil {
						r.err = rpc.NewError(rpc.CodeInternal, "Mac version report failed unexpectedly")
					}
					mu.Lock()
					active = nil
					close(r.done)
					mu.Unlock()
				}()
				result, err := report(life)
				r.versions, r.err = result.Versions, err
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
