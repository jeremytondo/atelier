package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// ListEntry is one peer in fleet.list.
type ListEntry struct {
	Host       string     `json:"host" doc:"The peer's short name, such as ws1."`
	DNSName    string     `json:"dns_name,omitempty" doc:"The peer's MagicDNS name."`
	Endpoint   string     `json:"endpoint" doc:"Where this server reaches the peer."`
	Status     State      `json:"status" doc:"online, connecting or unreachable."`
	InstanceID string     `json:"instance_id,omitempty" doc:"The peer server's instance_id, once reached."`
	LastSeen   *time.Time `json:"last_seen,omitempty" doc:"When the peer last answered or sent an event."`
	LastError  string     `json:"last_error,omitempty" doc:"Why the peer is unreachable."`
}

// List is fleet.list's result.
type List struct {
	Peers []ListEntry `json:"peers" doc:"The peers, sorted by host."`
}

// StatusParams is fleet.status's params.
type StatusParams struct {
	Host string `json:"host,omitempty" doc:"Only this peer, by its short name, such as ws1."`
}

// Status is fleet.status's result.
type Status struct {
	Peers []Snapshot `json:"peers" doc:"The peers' cached snapshots, sorted by host."`
	Local *Snapshot  `json:"local,omitempty" doc:"This machine's own snapshot, as this server reads it from itself: endpoint local, with its host.status and service versions. Read from this server on each call, when no host is asked for, within 4 seconds: what isn't read by then is left out, and local is absent if its server.status fails."`
}

// CallParams is fleet.call's params.
type CallParams struct {
	Host   string          `json:"host" doc:"The peer to call, by its short name, such as ws1."`
	Method string          `json:"method" doc:"The method to call on the peer, such as host.status."`
	Params json.RawMessage `json:"params,omitempty" doc:"The method's params, a JSON object; {} if left out."`
}

func (f *manager) register(r *rpc.Registry) {
	exampleTime := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
	entry := ListEntry{
		Host: "ws1", DNSName: "ws1.tailnet.ts.net", Endpoint: "http://ws1.tailnet.ts.net:8443", Status: Online,
		InstanceID: "daabe9a9-6f1c-4c3e-9a51-2f0d7f1e8b42", LastSeen: &exampleTime,
	}
	example := Snapshot{
		ListEntry: entry, HostID: "4362a220-5d8e-4b6a-9f0e-0c1d2e3f4a5b",
		APIRevision: server.APIRevision, Capabilities: []string{"server", "help", "host", "events", "op", "os", "fleet"}, AtelierVersion: "v0.4.0",
		Commit: "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90", Dirty: new(false),
	}
	eventsNote := "Changes to the cache are published as events: fleet.peer.added, fleet.peer.updated and fleet.peer.removed carry the peer's full snapshot, as fleet.status returns it; fleet.peer.restarted carries {host, previous_instance_id, instance_id} when a peer's instance_id changes, before the fleet.peer.updated with its new snapshot; fleet.ready is published once, with no data, when fleet.* goes live. Subscribe to fleet.* over GET /ws."

	rpc.Register(r, rpc.Spec{
		Name:        "fleet.list",
		Summary:     "List the fleet's peers and whether this server is connected to each.",
		Description: fmt.Sprintf("Peers are the other Atelier servers on the tailnet that this machine's owner owns: online Linux and macOS machines, untagged and not shared in. They're found through Tailscale every %.0f seconds.", interval.Seconds()),
		Notes: []string{
			"Answered from memory, without contacting the peers.",
			fmt.Sprintf("status is online when this server is connected to the peer and following its events, connecting before the first attempt ends, and unreachable after a failed one, with last_error saying why. Unreachable peers are retried with exponential backoff, up to %.0f seconds apart.", maxBackoff.Seconds()),
		},
		Examples:   []rpc.Example{{Title: "List the fleet", Params: struct{}{}, Result: List{Peers: []ListEntry{entry}}}},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(context.Context, struct{}) (List, error) {
		snaps, _ := f.snapshots("")
		list := List{Peers: make([]ListEntry, 0, len(snaps))}
		for _, s := range snaps {
			list.Peers = append(list.Peers, s.ListEntry)
		}
		return list, nil
	})

	rpc.Register(r, rpc.Spec{
		Name:        "fleet.status",
		Summary:     "Snapshot this machine and every peer, or one peer; peers come from this server's warm cache.",
		Description: "Each peer's identity (host_id, instance_id), API revision, build metadata (atelier_version, commit, dirty), capabilities, host.status, services' versions and last event, kept current from the events it pushes and served from memory, and this machine's own snapshot as local, read from this server when asked.",
		Notes: []string{
			eventsNote,
			"services is each managed service's versions and t3's verdict, as the peer's service.list reports them: read when the peer comes online, and replaced by each service.versions event it sends. Nothing is worked out here: needs_restart, behind, channel and the verdict are the peer's own. A peer that reports none, as an older one, has no services.",
			fmt.Sprintf("local is this machine, read from this server's own server.status, host.status and service.list on each call, with endpoint local, within %.0f seconds: a part that isn't read by then is left out, and the peers are returned all the same. It's left out when a host is asked for, or this server's server.status fails; no event carries it.", localTimeout.Seconds()),
			fmt.Sprintf("Each peer is checked every %.0f seconds: its capabilities, api_revision and build metadata are refreshed then, and a change is published as fleet.peer.updated. Its op.event events are followed, but not its op.log lines.", heartbeat.Seconds()),
			"Compare instance_id to tell when a peer restarted, and api_revision and capabilities to adapt to older or newer peers.",
			"A peer that's unreachable keeps the last snapshot it had, with last_error saying why it can't be reached now.",
		},
		Examples: []rpc.Example{
			{Title: "The whole fleet", Params: StatusParams{}, Result: Status{Peers: []Snapshot{example}}},
			{Title: "One peer", Params: StatusParams{Host: "ws1"}, Result: Status{Peers: []Snapshot{example}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(ctx context.Context, p StatusParams) (Status, error) {
		snaps, ok := f.snapshots(p.Host)
		if !ok {
			return Status{}, rpc.Errorf(rpc.CodeNotFound, "no peer %q in the fleet; see fleet.list", p.Host).WithField("host")
		}
		st := Status{Peers: snaps}
		if p.Host == "" {
			st.Local = f.localSnapshot(ctx)
		}
		return st, nil
	})

	rpc.Register(r, rpc.Spec{
		Name:        "fleet.call",
		Summary:     "Call any method on a peer, through this server's connection to it.",
		Description: "Forwards the call to the peer's tailnet listener, which admits this server as the tailnet owner's, and returns the peer's result, or its error unchanged.",
		Notes: []string{
			"Only local callers on server.sock may use it: over the tailnet listener it's refused, so a peer can't relay calls through this server to the rest of the fleet. Forwarding fleet.call itself is refused too.",
			"It fails with not_found for a host that isn't in the fleet, and unavailable for one that isn't online; see fleet.list.",
			"The peer checks its own capabilities, so a method it lacks fails there with not_supported.",
			"Only the caller's own timeout bounds the call, so a forwarded op.wait can wait as long as it asks to. events.subscribe doesn't forward: use atelier -H <peer> events, or this server's fleet.peer.updated events.",
			"It's tagged mutating because it may forward a mutating method.",
		},
		Examples: []rpc.Example{
			{Title: "Ask ws1 its host.status", Params: CallParams{Host: "ws1", Method: "host.status"}},
			{Title: "Update ws1's OS without rebooting", Params: CallParams{Host: "ws1", Method: "os.update", Params: json.RawMessage(`{"reboot":false}`)}, Result: json.RawMessage(`{"op_id":"op_01J","state":"running"}`)},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, func(ctx context.Context, p CallParams) (json.RawMessage, error) {
		if server.RequireLocal(ctx) != nil {
			return nil, rpc.NewError(rpc.CodeRefused, "fleet.call only takes local callers on server.sock, so peers can't relay calls through this server")
		}
		switch {
		case p.Host == "":
			return nil, rpc.NewError(rpc.CodeBadRequest, "host must name a peer, such as ws1").WithField("host")
		case p.Method == "":
			return nil, rpc.NewError(rpc.CodeBadRequest, "method must name the method to call on the peer, such as host.status").WithField("method")
		case p.Method == "fleet.call":
			return nil, rpc.NewError(rpc.CodeRefused, "fleet.call can't forward fleet.call; call the peer you mean directly").WithField("method")
		}
		if params := bytes.TrimSpace(p.Params); len(params) > 0 && params[0] != '{' && !bytes.Equal(params, []byte("null")) {
			return nil, rpc.NewError(rpc.CodeBadRequest, "params must be a JSON object").WithField("params")
		}
		return f.call(ctx, p.Host, p.Method, p.Params)
	})
}
