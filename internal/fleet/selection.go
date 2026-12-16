package fleet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/socket"
)

const (
	All  = "@all"
	Self = "@self"
)

// ValidateNames is shared by the CLI and coordinator. nil means omitted.
func ValidateNames(names []string) error {
	if names != nil && len(names) == 0 {
		return rpc.NewError(rpc.CodeBadRequest, "hosts cannot be empty").WithField("hosts")
	}
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "/:,= \t\n\r") || seen[name] {
			return rpc.NewError(rpc.CodeBadRequest, "hosts must be distinct nonempty names. Use --endpoint for an address").WithField("hosts")
		}
		if name == All && len(names) != 1 {
			return rpc.NewError(rpc.CodeBadRequest, "@all must be used alone").WithField("hosts")
		}
		seen[name] = true
	}
	return nil
}

func (f *manager) selectMembers(names []string) ([]Snapshot, error) {
	if err := ValidateNames(names); err != nil {
		return nil, err
	}
	all, stale := f.snapshots()
	if names == nil || names[0] == All {
		return all, nil
	}
	byName := map[string]Snapshot{}
	for _, s := range all {
		byName[s.Host] = s
		if s.Self {
			byName[Self] = s
		}
	}
	selected := make([]Snapshot, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		s, ok := byName[name]
		if !ok {
			s = Snapshot{ListEntry: ListEntry{Host: name, Status: Unknown, Stale: stale}}
		}
		if s.Status == Ambiguous || seen[s.Host] {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "duplicate or ambiguous host %q", name).WithField("hosts")
		}
		seen[s.Host] = true
		selected = append(selected, s)
	}
	slices.SortFunc(selected, func(a, b Snapshot) int { return strings.Compare(a.Host, b.Host) })
	return selected, nil
}

// Direct resolves without a coordinator. Include tagged nodes so a caller
// with only a notification grant can still reach the destination. The
// listener independently checks both identities and the actual grant.
func Direct(ctx context.Context, name string) (ListEntry, error) {
	st, err := tailscale.ReadStatus(ctx)
	if err != nil || !st.Running() {
		return ListEntry{}, rpc.Errorf(rpc.CodeUnavailable, "cannot resolve %q through Tailscale (%s)", name, fmt.Sprint(err))
	}
	return direct(st, name)
}

func direct(st tailscale.Status, name string) (ListEntry, error) {
	var found []Peer
	add := func(n *tailscale.Node, self bool) {
		if n == nil || n.ShareeNode {
			return
		}
		dns := strings.TrimSuffix(n.DNSName, ".")
		short, _, _ := strings.Cut(dns, ".")
		p := Peer{Host: short, DNSName: dns, NodeID: n.ID, Self: self, Offline: !self && !n.Online, ambiguous: n.ID == ""}
		if self {
			p.Target = "local"
		} else if len(n.TailscaleIPs) > 0 {
			if ip, err := netip.ParseAddr(n.TailscaleIPs[0]); err == nil {
				p.Target = "http://" + net.JoinHostPort(ip.String(), socket.TailnetPort)
			}
		}
		found = append(found, p)
	}
	add(st.Self, true)
	for _, n := range st.Peer {
		add(n, false)
	}
	self, peers := normalize(found)
	p, ok := peers[name]
	if !ok && self.Host == name && name != "" {
		p, ok = self, true
	}
	switch {
	case !ok:
		return ListEntry{}, rpc.Errorf(rpc.CodeNotFound, "no Tailscale host %q. Use --endpoint for an exact address", name)
	case p.ambiguous:
		return ListEntry{}, rpc.Errorf(rpc.CodeBadRequest, "ambiguous host %q", name)
	case p.Offline:
		return ListEntry{}, rpc.Errorf(rpc.CodeUnavailable, "%s is offline", name)
	case p.Target == "":
		return ListEntry{}, rpc.Errorf(rpc.CodeUnavailable, "no Tailscale address for %s", name)
	}
	return ListEntry{Host: name, NodeID: p.NodeID, DNSName: p.DNSName, Endpoint: p.Target, Self: p.Self, Status: Online}, nil
}
