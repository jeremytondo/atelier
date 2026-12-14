package server

import (
	"context"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Status is server.status's result.
type Status struct {
	AtelierVersion string         `json:"atelier_version"`
	Commit         string         `json:"commit,omitempty" doc:"Full Git commit SHA embedded at build time; omitted when built without VCS metadata."`
	Dirty          bool           `json:"dirty" doc:"Whether the binary was built from a working tree with uncommitted changes."`
	APIRevision    int            `json:"api_revision" doc:"The API revision this server speaks. It only grows."`
	APIMinRevision int            `json:"api_min_revision" doc:"The oldest API revision a client written against may still rely on."`
	HostID         string         `json:"host_id" doc:"Stable ID of this machine, kept across restarts and reboots."`
	InstanceID     string         `json:"instance_id" doc:"ID of this server process; it changes whenever the server restarts."`
	PID            int            `json:"pid"`
	StartedAt      time.Time      `json:"started_at"`
	Capabilities   []string       `json:"capabilities" doc:"What this server can do right now. Methods that need a missing capability fail with not_supported."`
	Listeners      []ListenerInfo `json:"listeners"`
	You            Caller         `json:"you" doc:"Who the server thinks you are, and how you were admitted."`
}

// ListenerInfo describes a listener in server.status.
type ListenerInfo struct {
	Endpoint  string    `json:"endpoint" doc:"unix://<path> for server.sock, tailnet://:<port> for the tailnet listener."`
	Admission Admission `json:"admission" doc:"Listener default, peer_credentials or tailscale_owner. See you.admission for actual access. Tagged VMs require an explicit manager grant."`
	Primary   bool      `json:"primary,omitempty" doc:"Whether local clients should use this listener."`
	// Addresses and Problem describe the tailnet listener only.
	Addresses []string `json:"addresses,omitempty" doc:"The tailnet listener's addresses, as host:port: one for each of this machine's tailnet addresses it's bound at now."`
	Problem   string   `json:"problem,omitempty" doc:"Why the tailnet listener isn't bound at every one of this machine's tailnet addresses, such as Tailscale not running; absent when it is."`
	Warning   string   `json:"warning,omitempty" doc:"Why the tailnet listener can't follow this machine's tailnet addresses now, while it stays bound where it is."`
}

// Whoami is server.whoami's result.
type Whoami struct {
	Host         string   `json:"host" doc:"This machine's hostname."`
	HostID       string   `json:"host_id"`
	Role         string   `json:"role" doc:"workstation, vm or mac."`
	Capabilities []string `json:"capabilities"`
	You          Caller   `json:"you"`
}

// Pong is server.ping's result.
type Pong struct {
	APIRevision    int    `json:"api_revision"`
	APIMinRevision int    `json:"api_min_revision"`
	HostID         string `json:"host_id" doc:"Stable identity, without probing live capabilities."`
	Pong           bool   `json:"pong" doc:"Always true."`
	InstanceID     string `json:"instance_id" doc:"ID of this server process, to tell whether it restarted."`
}

// you is the caller of the call in ctx.
func you(ctx context.Context) Caller {
	call, _ := CallFromContext(ctx)
	return call.Caller
}

func (s *Server) register() {
	none := []rpc.Example{{Title: "Call it", Params: struct{}{}}}

	rpc.Register(s.reg, rpc.Spec{
		Name:        "server.status",
		Summary:     "Describe this server: versions, identity, capabilities, listeners and who you are.",
		Description: "Compare instance_id to detect restarts, and api_revision and capabilities to adapt to older or newer servers.",
		Examples:    none,
		Safety:      rpc.ReadOnly,
	}, func(ctx context.Context, _ struct{}) (Status, error) {
		listeners := make([]ListenerInfo, 0, len(s.listeners))
		for _, l := range s.listeners {
			info := ListenerInfo{Endpoint: l.Endpoint(), Admission: l.Admission, Primary: l.Primary}
			if l.Admission == TailscaleOwner {
				info.Addresses, info.Problem, info.Warning = s.tailnetState()
			}
			listeners = append(listeners, info)
		}
		build := s.host.Build()
		return Status{
			AtelierVersion: build.Version,
			Commit:         build.Commit,
			Dirty:          build.Dirty,
			APIRevision:    APIRevision,
			APIMinRevision: APIMinRevision,
			HostID:         s.host.ID,
			InstanceID:     s.instanceID,
			PID:            s.pid,
			StartedAt:      s.startedAt,
			Capabilities:   s.capabilities(ctx),
			Listeners:      listeners,
			You:            you(ctx),
		}, nil
	})

	rpc.Register(s.reg, rpc.Spec{
		Name:        "server.whoami",
		Summary:     "Orient yourself: which machine this is, its role and capabilities, and who you are.",
		Description: "Call it before acting, to be sure you're on the machine you meant.",
		Examples:    none,
		Safety:      rpc.ReadOnly,
	}, func(ctx context.Context, _ struct{}) (Whoami, error) {
		return Whoami{
			Host:         s.host.Hostname(),
			HostID:       s.host.ID,
			Role:         s.host.Role(ctx),
			Capabilities: s.capabilities(ctx),
			You:          you(ctx),
		}, nil
	})

	rpc.Register(s.reg, rpc.Spec{
		Name:     "server.ping",
		Summary:  "Check identity and API compatibility without probing capabilities.",
		Examples: []rpc.Example{{Title: "Ping", Params: struct{}{}, Result: Pong{Pong: true, APIRevision: APIRevision, APIMinRevision: APIMinRevision, HostID: "4362a220-5d8e-4b6a-9f0e-0c1d2e3f4a5b", InstanceID: "daabe9a9-6f1c-4c3e-9a51-2f0d7f1e8b42"}}},
		Safety:   rpc.ReadOnly,
	}, func(context.Context, struct{}) (Pong, error) {
		return Pong{Pong: true, APIRevision: APIRevision, APIMinRevision: APIMinRevision, HostID: s.host.ID, InstanceID: s.instanceID}, nil
	})
}

// Compatibility compares the two supported API ranges. Core and app
// releases are independent, so differing release numbers alone say nothing.
func (s Status) Compatibility() string {
	switch {
	case s.APIRevision <= 0 || s.APIMinRevision > s.APIRevision:
		return "unknown"
	case s.APIRevision < APIMinRevision || s.APIMinRevision > APIRevision:
		return "incompatible"
	case s.APIMinRevision <= 0:
		return "unknown"
	default:
		return "compatible"
	}
}
