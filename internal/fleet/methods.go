package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// ListEntry is one member in fleet.list: this machine or a peer.
type ListEntry struct {
	NodeID     string     `json:"node_id,omitempty" doc:"Stable discovery node ID when known."`
	HostID     string     `json:"host_id,omitempty" doc:"Last verified Atelier identity. Absent until known."`
	Stale      bool       `json:"discovery_stale,omitempty" doc:"Discovery failed. Cached observations cannot prove membership."`
	Host       string     `json:"host" doc:"The member's short name, such as ws1."`
	DNSName    string     `json:"dns_name,omitempty" doc:"The member's MagicDNS name."`
	Self       bool       `json:"self,omitempty" doc:"true for this machine, the one this server runs on; absent for its peers."`
	Endpoint   string     `json:"endpoint" doc:"Where this server reaches the member: local for this machine."`
	Status     State      `json:"status" doc:"online, connecting, offline (asleep), unreachable (server failed), ambiguous or unknown (requested name absent)."`
	InstanceID string     `json:"instance_id,omitempty" doc:"The member server's instance_id, once reached."`
	LastSeen   *time.Time `json:"last_seen,omitempty" doc:"When the peer last answered or sent an event; for this machine, when its snapshot last changed."`
	LastError  string     `json:"last_error,omitempty" doc:"Why the peer is unreachable."`
}

// List is fleet.list's result.
type List struct {
	Peers []ListEntry `json:"peers" doc:"The fleet's members, this machine and its peers, sorted by host."`
}

// StatusParams is fleet.status's params.
type StatusParams struct {
	Hosts []string `json:"hosts,omitempty" doc:"Distinct case-sensitive names from fleet.list. Use the displayed host even for self. Omit for all. Unknown names get an unknown row. Empty and ambiguous selections fail."`
}

// Status is fleet.status's result.
type Status struct {
	Peers []Snapshot `json:"peers" doc:"The members' cached snapshots, this machine's and its peers', sorted by host."`
}

// CallParams is fleet.call's params.
type CallParams struct {
	Host   string          `json:"host" doc:"The member to call, by its short name, such as ws1."`
	Method string          `json:"method" doc:"The method to call on the member, such as host.status."`
	Params json.RawMessage `json:"params,omitempty" doc:"The method's params, a JSON object; {} if left out."`
}

func (f *manager) register(r *rpc.Registry) {
	f.registerUpgrades(r)
	rpc.Register(r, rpc.Spec{Name: "fleet.activity", Summary: "Find waiting T3 threads and blocked or errored Rex agents before other active work.", Description: "Local coordinator only. Check each source state for missing or truncated coverage. Open a T3 link or explicitly call rex.focus with session and block on the named host. Reading never focuses anything.", LocalOnly: true, Safety: rpc.ReadOnly, Capability: capability, Examples: []rpc.Example{{Title: "Two machines", Params: StatusParams{Hosts: []string{"mini", "ws1"}}}}}, f.activity)
	rpc.Register(r, rpc.Spec{Name: "fleet.drift", Summary: "Explain version and channel differences and each host's allowed global mise updates.", Description: "Compares cached live members as fleet.status does. Ties mark all known values. Reads mise.status independently. A difference never sets a desired version.", LocalOnly: true, Safety: rpc.ReadOnly, Capability: capability, Examples: []rpc.Example{{Title: "Compare Node on selected hosts", Params: ToolsParams{StatusParams: StatusParams{Hosts: []string{"ws1", "mini"}}, Tools: []string{"node"}}}}}, f.drift)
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
	eventsNote := "Changes to the cache are published as events: fleet.peer.added, fleet.peer.updated and fleet.peer.removed carry the member's full snapshot, as fleet.status returns it; fleet.peer.restarted carries {host, previous_instance_id, instance_id} when a peer's instance_id changes, before the fleet.peer.updated with its new snapshot; fleet.ready is published once, with no data, when fleet.* goes live. Subscribe to fleet.* over GET /ws."
	selfNote := "This machine is flagged self and starts connecting until its first local read. If its hostname conflicts with a discovered peer, its display name gains an @ prefix. Renames and replacements publish removal and addition. Offline members retain observations while their discovery identity is unchanged. discovery_stale marks peers and unknown names after a failed poll. Self remains a local observation."

	rpc.Register(r, rpc.Spec{
		Name:        "fleet.list",
		Summary:     "List the fleet's members, this machine and its peers, and whether this server is connected to each.",
		Description: fmt.Sprintf("The members are this machine, flagged self, and its peers: known personal Linux and macOS machines and an explicitly configured development VM. Peers are found through Tailscale every %.0f seconds.", interval.Seconds()),
		Notes: []string{
			"Answered from memory, without contacting the peers.",
			fmt.Sprintf("status is online when this server is connected to the peer and following its events, connecting before the first attempt ends, and unreachable after a failed one, with last_error saying why. Unreachable peers are retried with exponential backoff, up to %.0f seconds apart.", maxBackoff.Seconds()),
			selfNote,
		},
		Examples:   []rpc.Example{{Title: "List the fleet", Params: struct{}{}, Result: List{Peers: []ListEntry{selfEntry, entry}}}},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(_ context.Context, p StatusParams) (List, error) {
		snaps, err := f.selectMembers(p.Hosts)
		if err != nil {
			return List{}, err
		}
		list := List{Peers: make([]ListEntry, 0, len(snaps))}
		for _, s := range snaps {
			list.Peers = append(list.Peers, s.ListEntry)
		}
		return list, nil
	})

	rpc.Register(r, rpc.Spec{
		Name:        "fleet.status",
		Summary:     "Snapshot every member of the fleet, this machine and its peers, or selected members, from this server's warm cache.",
		Description: "Each member's identity (host_id, instance_id), API revision, build metadata (atelier_version, commit, dirty), capabilities, host.status, services' versions and last event, kept current from the events it publishes and served from memory.",
		Notes: []string{
			eventsNote,
			selfNote,
			"services is each managed service's versions and t3's verdict, as the member's service.list reports them: read when the member comes online, and replaced by each service.versions event it publishes. Nothing is worked out here: needs_restart, behind, channel and the verdict are the member's own. A member that reports none, as an older peer, has no services.",
			fmt.Sprintf("Each member is checked every %.0f seconds: its capabilities, api_revision and build metadata are refreshed then, and a change is published as fleet.peer.updated. Its job.event events are followed, but not its job.log lines.", heartbeat.Seconds()),
			"Compare instance_id to tell when a peer restarted, and api_revision and capabilities to adapt to older or newer peers.",
			"A peer that's unreachable keeps the last snapshot it had, with last_error saying why it can't be reached now.",
		},
		Examples: []rpc.Example{
			{Title: "The whole fleet", Params: StatusParams{}, Result: Status{Peers: []Snapshot{selfExample, example}}},
			{Title: "One peer", Params: StatusParams{Hosts: []string{"ws1"}}, Result: Status{Peers: []Snapshot{example}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(_ context.Context, p StatusParams) (Status, error) {
		snaps, err := f.selectMembers(p.Hosts)
		if err != nil {
			return Status{}, err
		}
		return Status{Peers: snaps}, nil
	})

	rpc.Register(r, rpc.Spec{
		Name:        "fleet.call",
		Summary:     "Call any method on a member of the fleet: a peer, through this server's connection to it, or this machine.",
		Description: "Forwards the call to the peer's tailnet listener, which checks the caller's authenticated identity, and returns the peer's result, or its error unchanged. For this machine, the member flagged self, the method runs on this server, as atelier api call would run it, so every member of fleet.list is called the same way.",
		Notes: []string{
			"Only local callers on server.sock may use it: over the tailnet listener it's refused, so a peer can't relay calls through this server to the rest of the fleet. Forwarding fleet.call itself is refused too, this machine included.",
			"An absent host returns not_found. Ambiguous or stale membership returns refused. A peer that is not online returns unavailable. Check fleet.list.",
			"The member checks its own capabilities, so a method it lacks fails there with not_supported.",
			"Only the caller's own timeout bounds the call, so a forwarded job.wait can wait as long as it asks to. events.subscribe doesn't forward: use atelier -S <peer> events, or this server's fleet.peer.updated events.",
			"When forwarding a job change to this server or a peer, the original caller must declare its revision. " + rpc.RevisionNote,
			"A lost change reply can leave acceptance unknown. Keep the destination host and any verified host_id. Use the same relay for job.list and state reads. Never replay the change automatically.",
			"It's tagged mutating because it may forward a mutating method.",
		},
		Examples: []rpc.Example{
			{Title: "Ask ws1 its host.status", Params: CallParams{Host: "ws1", Method: "host.status"}},
			{Title: "Update ws1's OS without rebooting", Params: CallParams{Host: "ws1", Method: "os.update", Params: json.RawMessage(`{"reboot":false}`)}, Result: json.RawMessage(`{"job_id":"job_01J","state":"running"}`)},
		},
		Safety:     rpc.Mutating,
		LocalOnly:  true,
		Capability: capability,
	}, func(ctx context.Context, p CallParams) (json.RawMessage, error) {
		switch {
		case p.Host == "":
			return nil, rpc.NewError(rpc.CodeBadRequest, "host must name a member of the fleet, such as ws1").WithField("host")
		case p.Method == "":
			return nil, rpc.NewError(rpc.CodeBadRequest, "method must name the method to call on the member, such as host.status").WithField("method")
		case p.Method == "fleet.call":
			return nil, rpc.NewError(rpc.CodeRefused, "fleet.call can't forward fleet.call; call the member you mean directly").WithField("method")
		}
		if params := bytes.TrimSpace(p.Params); len(params) > 0 && params[0] != '{' && !bytes.Equal(params, []byte("null")) {
			return nil, rpc.NewError(rpc.CodeBadRequest, "params must be a JSON object").WithField("params")
		}
		return f.call(ctx, p.Host, p.Method, p.Params)
	})
}

// CommandMethods provides offline CLI help and schema checks.
func CommandMethods() map[string]rpc.MethodDefinition {
	r := rpc.New(nil)
	new(manager).register(r)
	defs := map[string]rpc.MethodDefinition{}
	for _, m := range r.StaticCatalog().Methods {
		if strings.HasPrefix(m.Name, "fleet.") {
			defs[m.Name] = m
		}
	}
	return defs
}

func (f *manager) selectMembers(names []string) ([]Snapshot, error) {
	all, stale := f.snapshots()
	if names == nil {
		return all, nil
	}
	if len(names) == 0 {
		return nil, rpc.NewError(rpc.CodeBadRequest, "hosts cannot be empty").WithField("hosts")
	}
	byName := map[string]Snapshot{}
	for _, s := range all {
		byName[s.Host] = s
	}
	names = slices.Sorted(slices.Values(names))
	selected := make([]Snapshot, 0, len(names))
	for i, name := range names {
		if name == "" || strings.TrimSpace(name) != name || i > 0 && names[i-1] == name {
			return nil, rpc.NewError(rpc.CodeBadRequest, "hosts must be distinct nonempty names").WithField("hosts")
		}
		s, found := byName[name]
		if !found {
			s = Snapshot{ListEntry: ListEntry{Host: name, Status: Unknown, Stale: stale}}
		}
		if s.Status == Ambiguous {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "ambiguous fleet name %q", name).WithField("hosts")
		}
		selected = append(selected, s)
	}
	return selected, nil
}
