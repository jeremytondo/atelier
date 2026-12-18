// Package host describes the machine the server runs on: its stable identity
// and its status, served as host.status.
package host

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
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
	// Build is the Atelier build's identity: version, commit, and dirty state.
	Build func() version.Info
}

// DefaultProbes read the real machine.
func DefaultProbes() Probes {
	return Probes{
		Hostname:  os.Hostname,
		VM:        system.VM,
		OSImage:   system.AtelierLinux,
		Tailscale: tailscale.ReadStatus,
		Build:     version.Current,
	}
}

// Host is the machine the server runs on.
type Host struct {
	ID     string
	probes Probes

	vmOnce sync.Once
	vm     bool

	// tailnetMu guards the cached tailnet and the probe in flight, never a
	// probe itself.
	tailnetMu      sync.Mutex
	tailnet        Tailnet
	tailnetErr     error
	tailnetExpires time.Time
	// tailnetProbe is closed when the probe in flight finishes.
	tailnetProbe chan struct{}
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
	if probes.Build == nil {
		probes.Build = defaults.Build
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

// Role is the machine's kind in the workshop: mac on macOS, and vm or
// workstation on Linux. Distinct from setup's role (desktop/workstation);
// a Linux VM is set up as a workstation.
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

// Build is the Atelier build's identity.
func (h *Host) Build() version.Info {
	return h.probes.Build()
}

// Version is the Atelier build's version.
func (h *Host) Version() string {
	return h.Build().Version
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
	OSImageVersion string          `json:"os_image_version,omitempty" doc:"The Atelier OS image version, on a machine that runs one."`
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

// How long Tailnet trusts what it has read, and a failure to read it.
const (
	tailnetTTL     = time.Minute
	tailnetFailTTL = 5 * time.Second
)

// Tailnet is this machine's place on the tailnet, as the tailnet listener's
// admission needs it.
type Tailnet struct {
	// Owner is the login of the tailnet user who owns this machine.
	Owner string
	// Self is this machine's node.
	Self tailscale.Node
}

// Tailnet returns this machine's tailnet owner and node. Tagged machines
// have no owner and require explicit grants. What it reads is cached for a minute, and a failure for five
// seconds; concurrent callers share one probe.
func (h *Host) Tailnet(ctx context.Context) (Tailnet, error) {
	for {
		h.tailnetMu.Lock()
		if time.Now().Before(h.tailnetExpires) {
			t, err := h.tailnet, h.tailnetErr
			h.tailnetMu.Unlock()
			return t, err
		}
		if probe := h.tailnetProbe; probe != nil {
			h.tailnetMu.Unlock()
			select {
			case <-probe:
				continue
			case <-ctx.Done():
				return Tailnet{}, ctx.Err()
			}
		}
		done := make(chan struct{})
		h.tailnetProbe = done
		h.tailnetMu.Unlock()

		// The result is shared, so this caller's cancellation mustn't fail it.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
		t, err := h.ReadTailnet(probeCtx)
		cancel()
		ttl := tailnetTTL
		if err != nil {
			ttl = tailnetFailTTL
		}
		h.tailnetMu.Lock()
		h.tailnet, h.tailnetErr, h.tailnetExpires = t, err, time.Now().Add(ttl)
		h.tailnetProbe = nil
		h.tailnetMu.Unlock()
		close(done)
		return t, err
	}
}

// TailscaleStatus returns fresh discovery data for a pinned transfer.
func (h *Host) TailscaleStatus(ctx context.Context) (tailscale.Status, error) {
	return h.probes.Tailscale(ctx)
}

// ReadTailnet reads the current self identity without trusting cached tags.
func (h *Host) ReadTailnet(ctx context.Context) (Tailnet, error) {
	status, err := h.probes.Tailscale(ctx)
	if err != nil {
		return Tailnet{}, err
	}
	if !status.Running() {
		return Tailnet{}, fmt.Errorf("tailscale isn't running (its state is %q)", status.BackendState)
	}
	profile, ok := status.Owner()
	if !ok && (status.Self == nil || len(status.Self.Tags) == 0) {
		return Tailnet{}, errors.New("this machine has no owner on the tailnet")
	}
	return Tailnet{Owner: profile.LoginName, Self: *status.Self}, nil
}

// ErrOffTailnet means Tailscale isn't installed, running or logged in, so
// the machine has no tailnet addresses.
var ErrOffTailnet = errors.New("this machine isn't on the tailnet")

// TailnetAddrs reads this machine's tailnet addresses now, uncached. It
// fails with ErrOffTailnet when Tailscale isn't installed, or isn't running
// and logged in.
func (h *Host) TailnetAddrs(ctx context.Context) ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	status, err := h.probes.Tailscale(ctx)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil, fmt.Errorf("%w: tailscale isn't installed", ErrOffTailnet)
	case err != nil:
		return nil, err
	case !status.Running():
		return nil, fmt.Errorf("%w: Tailscale's state is %q", ErrOffTailnet, status.BackendState)
	case status.Self == nil:
		return nil, errors.New("tailscale status names no Self")
	}
	var addrs []netip.Addr
	for _, s := range status.Self.TailscaleIPs {
		if a, err := netip.ParseAddr(s); err == nil {
			addrs = append(addrs, a.Unmap())
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("tailscale status gives this machine no tailnet addresses")
	}
	return addrs, nil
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
