// Package host describes the machine the server runs on: its stable identity
// and its status, served as host.status.
package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/system"
	"github.com/jeremytondo/atelier/internal/version"
)

// Probes read the machine's state. Tests replace them, so they never run the
// real tools.
type Probes struct {
	Hostname func() (string, error)
	// VM reports whether the machine is a virtual machine.
	VM func(ctx context.Context) bool
	// OSImage returns the version of the OS image the machine runs, if any.
	OSImage func() (string, bool)
	// Tailscale reads Tailscale's state.
	Tailscale func(ctx context.Context) (tailscale.Status, error)
	// Version is the Atelier build's version.
	Version func() string
}

// DefaultProbes read the real machine.
func DefaultProbes() Probes {
	return Probes{
		Hostname:  os.Hostname,
		VM:        system.VM,
		OSImage:   system.AtelierLinux,
		Tailscale: tailscale.ReadStatus,
		Version:   version.String,
	}
}

// Host is the machine the server runs on.
type Host struct {
	ID     string
	probes Probes

	vmOnce sync.Once
	vm     bool

	// ownerMu guards the cached tailnet owner, never a probe.
	ownerMu      sync.Mutex
	owner        string
	ownerExpires time.Time
}

// New returns the host with the given host_id, read with probes. Any probe
// left nil reads the real machine.
func New(id string, probes Probes) *Host {
	defaults := DefaultProbes()
	if probes.Hostname == nil {
		probes.Hostname = defaults.Hostname
	}
	if probes.VM == nil {
		probes.VM = defaults.VM
	}
	if probes.OSImage == nil {
		probes.OSImage = defaults.OSImage
	}
	if probes.Tailscale == nil {
		probes.Tailscale = defaults.Tailscale
	}
	if probes.Version == nil {
		probes.Version = defaults.Version
	}
	return &Host{ID: id, probes: probes}
}

// probeTimeout bounds each probe that runs a program, so host.status stays
// quick when a tool hangs.
const probeTimeout = 3 * time.Second

// Hostname is the machine's hostname, or "" if it can't be read.
func (h *Host) Hostname() string {
	name, err := h.probes.Hostname()
	if err != nil {
		return ""
	}
	return name
}

// VM reports whether the machine is a virtual machine. It's probed once.
func (h *Host) VM(ctx context.Context) bool {
	h.vmOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
		defer cancel()
		h.vm = h.probes.VM(ctx)
	})
	return h.vm
}

// Role is the part the machine plays in the workshop: mac on macOS, and on
// Linux vm or workstation.
func (h *Host) Role(ctx context.Context) string {
	return role(runtime.GOOS, h.VM(ctx))
}

func role(goos string, vm bool) string {
	switch {
	case goos == "darwin":
		return "mac"
	case goos == "linux" && vm:
		return "vm"
	case goos == "linux":
		return "workstation"
	}
	return goos
}

// Version is the Atelier build's version.
func (h *Host) Version() string {
	return h.probes.Version()
}

// Status is host.status's result.
type Status struct {
	HostID         string          `json:"host_id" doc:"Stable ID of this machine, kept across restarts and reboots."`
	Hostname       string          `json:"hostname"`
	OS             string          `json:"os" doc:"linux or darwin."`
	Arch           string          `json:"arch" doc:"amd64 or arm64."`
	VM             bool            `json:"vm" doc:"Whether the machine is a virtual machine."`
	Role           string          `json:"role" doc:"workstation, vm or mac."`
	AtelierVersion string          `json:"atelier_version"`
	OSImageVersion string          `json:"os_image_version,omitempty" doc:"The Atelier Linux image version, on a machine that runs one."`
	Tailscale      TailscaleStatus `json:"tailscale"`
}

// TailscaleStatus is the machine's place on the tailnet.
type TailscaleStatus struct {
	State   string `json:"state" doc:"running, stopped, starting, needs_login, needs_machine_auth, no_state, not_installed or unavailable."`
	DNSName string `json:"dns_name,omitempty" doc:"The machine's MagicDNS name."`
	Owner   string `json:"owner,omitempty" doc:"Login of the tailnet user who owns this machine."`
}

// Status reads the machine's status.
func (h *Host) Status(ctx context.Context) Status {
	s := Status{
		HostID:         h.ID,
		Hostname:       h.Hostname(),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		VM:             h.VM(ctx),
		Role:           h.Role(ctx),
		AtelierVersion: h.Version(),
		Tailscale:      h.tailscale(ctx),
	}
	if image, ok := h.probes.OSImage(); ok {
		s.OSImageVersion = image
	}
	return s
}

func (h *Host) tailscale(ctx context.Context) TailscaleStatus {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	status, err := h.probes.Tailscale(ctx)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return TailscaleStatus{State: "not_installed"}
	case err != nil:
		return TailscaleStatus{State: "unavailable"}
	}
	ts := TailscaleStatus{State: snakeCase(status.BackendState)}
	if ts.State == "" {
		ts.State = "no_state"
	}
	if status.Self != nil {
		ts.DNSName = strings.TrimSuffix(status.Self.DNSName, ".")
	}
	if owner, ok := status.Owner(); ok {
		ts.Owner = owner.LoginName
	}
	return ts
}

// ownerTTL is how long TailnetOwner trusts an owner it has read.
const ownerTTL = time.Minute

// TailnetOwner returns the login of the tailnet user who owns this machine.
// It fails unless Tailscale is running and the machine has an owner, which a
// tagged machine doesn't. An owner it reads is cached for a minute.
func (h *Host) TailnetOwner(ctx context.Context) (string, error) {
	h.ownerMu.Lock()
	owner, expires := h.owner, h.ownerExpires
	h.ownerMu.Unlock()
	if owner != "" && time.Now().Before(expires) {
		return owner, nil
	}

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	status, err := h.probes.Tailscale(ctx)
	if err != nil {
		return "", err
	}
	if !status.Running() {
		return "", fmt.Errorf("tailscale isn't running (its state is %q)", status.BackendState)
	}
	profile, ok := status.Owner()
	if !ok {
		return "", errors.New("this machine has no owner on the tailnet")
	}
	h.ownerMu.Lock()
	h.owner, h.ownerExpires = profile.LoginName, time.Now().Add(ownerTTL)
	h.ownerMu.Unlock()
	return profile.LoginName, nil
}

// snakeCase turns Tailscale's CamelCase states, such as NeedsLogin, into
// snake_case.
func snakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Register adds the host.* methods to the registry.
func Register(r *rpc.Registry, h *Host) {
	rpc.Register(r, rpc.Spec{
		Name:        "host.status",
		Summary:     "Describe this machine: identity, OS, role, versions and Tailscale state.",
		Description: "Machine identity and health. host_id is stable across restarts; compare it to tell machines apart.",
		Notes: []string{
			"tailscale.state is unavailable when Tailscale's state can't be read, and not_installed when Tailscale isn't installed.",
		},
		Examples: []rpc.Example{{Title: "Describe this machine", Params: struct{}{}}},
		Safety:   rpc.ReadOnly,
	}, func(ctx context.Context, _ struct{}) (Status, error) {
		return h.Status(ctx), nil
	})
}
