package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// ListEntry is one member in host.list: this machine or a peer.
type ListEntry struct {
	NodeID     string     `json:"node_id,omitempty" doc:"Stable discovery node ID when known."`
	HostID     string     `json:"host_id,omitempty" doc:"Last verified Atelier identity. Absent until known."`
	Stale      bool       `json:"discovery_stale,omitempty" doc:"Discovery failed. Cached observations cannot prove membership."`
	Host       string     `json:"host" doc:"The member's short name, such as ws1."`
	DNSName    string     `json:"dns_name,omitempty" doc:"The member's MagicDNS name."`
	Self       bool       `json:"self,omitempty" doc:"true for this machine, the one this server runs on; absent for its peers."`
	Endpoint   string     `json:"endpoint" doc:"Where this server reaches the member: local for this machine."`
	Status     State      `json:"status" doc:"online, connecting, offline, unreachable from this server, ambiguous or unknown (requested name absent)."`
	InstanceID string     `json:"instance_id,omitempty" doc:"The member server's instance_id, once reached."`
	LastSeen   *time.Time `json:"last_seen,omitempty" doc:"When the peer last answered or sent an event; for this machine, when its snapshot last changed."`
	LastError  string     `json:"last_error,omitempty" doc:"Why the peer is unreachable."`
}

// ListParams selects cached observations.
type ListParams struct {
	StatusParams
	IncludeStatus bool `json:"include_status,omitempty" doc:"Include cached snapshots, never a live probe."`
}
type Inventory struct {
	Hosts []Snapshot `json:"hosts" doc:"Selected hosts, including this server when selected. Offline entries retain last known facts."`
}

// StatusParams selects members of a coordinator.
type StatusParams struct {
	Hosts []string `json:"hosts,omitempty" doc:"Distinct names from host.list. @self means this machine and @all must stand alone. Empty and ambiguous selections fail."`
}

// CallParams is host.call's params.
type CallParams struct {
	Hosts  []string        `json:"hosts" doc:"Exactly one host name or @self."`
	Method string          `json:"method" doc:"The method to call on the member, such as host.status."`
	Params json.RawMessage `json:"params,omitempty" doc:"The method's params, a JSON object; {} if left out."`
}

func (f *manager) register(r *rpc.Registry) {
	f.registerTransfers(r)
	f.registerUpgrades(r)
	rpc.Register(r, rpc.Spec{Name: "tools.compare", Summary: "Group installed global tools by request and version, without release lookups.", Description: "Omit hosts for all. Read each inventory coverage before comparing. Missing installations and unconfigured tools are distinct.", LocalOnly: true, Safety: rpc.ReadOnly, Capability: capability, Examples: []rpc.Example{{Title: "Compare Node", Params: ToolsParams{Tools: []string{"node"}}}}}, f.compareTools)
	rpc.Register(r, rpc.Spec{Name: "host.activity", Summary: "Find waiting T3 threads and blocked or errored Rex agents before other active work.", Description: "Local coordinator only. Omit hosts for this machine. Check each source state for missing or truncated coverage. Open a T3 link or explicitly call rex.focus with session and block on the named host. Reading never focuses anything.", LocalOnly: true, Safety: rpc.ReadOnly, Capability: capability, Examples: []rpc.Example{{Title: "Two machines", Params: StatusParams{Hosts: []string{"mini", "ws1"}}}}}, f.activity)

	exampleTime := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
	entry := ListEntry{
		HostID: "4362a220-5d8e-4b6a-9f0e-0c1d2e3f4a5b", Host: "ws1", DNSName: "ws1.tailnet.ts.net", Endpoint: "http://ws1.tailnet.ts.net:8443", Status: Online,
		InstanceID: "daabe9a9-6f1c-4c3e-9a51-2f0d7f1e8b42", LastSeen: &exampleTime,
	}
	selfTime := exampleTime.Add(-5 * time.Minute)
	selfEntry := ListEntry{
		HostID: "9e8d7c6b-5a49-4382-a716-f5e4d3c2b1a0", Host: "mini", DNSName: "mini.tailnet.ts.net", Self: true, Endpoint: "local", Status: Online,
		InstanceID: "5b0c7e21-93d4-4f6a-8b2e-1c3d4e5f6a7b", LastSeen: &selfTime,
	}
	example := Snapshot{
		ListEntry:   entry,
		APIRevision: server.APIRevision, Capabilities: []string{"server", "help", "host", "events", "job", "os", "fleet"}, AtelierVersion: "v0.4.0",
		Commit: "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90", Dirty: new(false),
	}
	selfExample := Snapshot{
		ListEntry:   selfEntry,
		APIRevision: server.APIRevision, Capabilities: []string{"server", "help", "host", "events", "job", "launchd", "fleet"}, AtelierVersion: "v0.4.0",
		Commit: "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90", Dirty: new(false),
	}
	eventsNote := "Changes to the cache are published as events: host.list.added, host.list.updated and host.list.removed carry the member's full snapshot, as host.list returns it; host.list.restarted carries {host, previous_instance_id, instance_id} when a peer's instance_id changes, before the host.list.updated with its new snapshot; host.list.ready is published once, with no data, when host.list.* goes live. Subscribe to host.list.* over GET /ws."
	selfNote := "This machine is flagged self and starts connecting until its first local read. If its hostname conflicts with a discovered peer, its display name gains an @ prefix. Renames and replacements publish removal and addition. Offline members retain observations while their discovery identity is unchanged. discovery_stale marks peers and unknown names after a failed poll. Self remains a local observation."

	rpc.Register(r, rpc.Spec{Name: "host.list", Summary: "Read saved host information without contacting any host.", Description: "Omit hosts for all known machines. Include status for saved observations and timestamps.", Notes: []string{selfNote, eventsNote}, Examples: []rpc.Example{{Title: "Saved details", Params: ListParams{IncludeStatus: true}, Result: Inventory{Hosts: []Snapshot{selfExample, example}}}}, Safety: rpc.ReadOnly, Capability: capability}, func(_ context.Context, p ListParams) (Inventory, error) {
		snaps, err := f.selectMembers(p.Hosts)
		if !p.IncludeStatus {
			for i, s := range snaps {
				snaps[i] = Snapshot{ListEntry: s.ListEntry, APIRevision: s.APIRevision, APIMinRevision: s.APIMinRevision, Compatibility: s.Compatibility}
			}
		}
		return Inventory{Hosts: snaps}, err
	})
	rpc.Register(r, rpc.Spec{
		Name:        "host.call",
		Summary:     "Relay an RPC to a named fleet member through the local server.",
		Description: "Forwards the call to the peer's tailnet listener, which checks the caller's authenticated identity, and returns the peer's result, or its error unchanged. For this machine, the member flagged self, the method runs on this server, as atelier api call would run it, so every member of host.list is called the same way.",
		Notes: []string{
			"Only local callers on server.sock may use it: over the tailnet listener it's refused, so a peer can't relay calls through this server to the rest of the fleet. Forwarding host.call itself is refused too, this machine included.",
			"An absent host returns not_found. Ambiguous or stale membership returns refused. A peer that is not online returns unavailable. Check host.list.",
			"The member checks its own capabilities, so a method it lacks fails there with not_supported.",
			"Only the caller's own timeout bounds the call, so a forwarded job.wait can wait as long as it asks to. events.subscribe doesn't forward: use atelier --host NAME events, or this server's host.list.updated events.",
			"When forwarding a change to this server or a peer, the original caller must declare its revision. " + rpc.RevisionNote,
			"A lost change reply can leave acceptance unknown. Keep the destination host and any verified host_id. Use the same relay for job.list and state reads. Never replay the change automatically.",
			"It's tagged mutating because it may forward a mutating method.",
		},
		Examples: []rpc.Example{
			{Title: "Ask ws1 its host.status", Params: CallParams{Hosts: []string{"ws1"}, Method: "host.status"}},
			{Title: "Update ws1's OS without rebooting", Params: CallParams{Hosts: []string{"ws1"}, Method: "os.update", Params: json.RawMessage(`{"reboot":false}`)}, Result: job.ExampleStart("os.update")},
		},
		Safety:     rpc.Mutating,
		LocalOnly:  true,
		Capability: capability,
	}, func(ctx context.Context, p CallParams) (json.RawMessage, error) {
		switch {
		case len(p.Hosts) != 1 || p.Hosts[0] == All:
			return nil, rpc.NewError(rpc.CodeBadRequest, "hosts must contain exactly one name or @self").WithField("hosts")
		case p.Method == "":
			return nil, rpc.NewError(rpc.CodeBadRequest, "method must name the method to call on the member, such as host.status").WithField("method")
		case p.Method == "host.call":
			return nil, rpc.NewError(rpc.CodeRefused, "host.call can't forward host.call; call the member you mean directly").WithField("method")
		}
		if params := bytes.TrimSpace(p.Params); len(params) > 0 && params[0] != '{' && !bytes.Equal(params, []byte("null")) {
			return nil, rpc.NewError(rpc.CodeBadRequest, "params must be a JSON object").WithField("params")
		}
		if err := ValidateNames(p.Hosts); err != nil {
			return nil, err
		}
		return f.call(ctx, p.Hosts[0], p.Method, p.Params)
	})
}

// CommandMethods provides offline CLI help and schema checks.
func CommandMethods() map[string]rpc.MethodDefinition {
	r := rpc.New(nil)
	new(manager).register(r)
	defs := map[string]rpc.MethodDefinition{}
	for _, m := range r.StaticCatalog().Methods {
		if strings.HasPrefix(m.Name, "host.") || strings.HasPrefix(m.Name, "tools.") || m.Name == "job.recover" || m.Name == TransferMethod {
			defs[m.Name] = m
		}
	}
	return defs
}
