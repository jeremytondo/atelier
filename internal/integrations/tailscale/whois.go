package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"github.com/jeremytondo/atelier/internal/command"
)

// WhoIs is the part of `tailscale whois --json` Atelier reads: the machine
// that has a tailnet address, and the user who owns it.
//
// It comes from the tailscale command rather than tailscaled's LocalAPI
// socket, which Tailscale's Mac app doesn't have.
type WhoIs struct {
	Node        *WhoIsNode
	UserProfile *UserProfile
}

// WhoIsNode is a machine as `tailscale whois --json` describes it.
type WhoIsNode struct {
	// StableID is the node's stable ID, which `tailscale status --json`
	// calls ID.
	StableID string
	// Name is the node's MagicDNS name, with a trailing dot.
	Name string
	// User is the ID of the user who owns the node.
	User int64
	// Sharer is the user who shared the node into this tailnet, or 0 when
	// it wasn't shared in.
	Sharer int64
	// Tags are the node's ACL tags. A tagged node belongs to no user.
	Tags []string
}

// ReadWhoIs runs `tailscale whois --json ip`, which says which machine and
// user have the tailnet address ip. Any user can ask, without root.
func ReadWhoIs(ctx context.Context, ip netip.Addr) (WhoIs, error) {
	out, err := command.Output(ctx, Command(), "whois", "--json", ip.Unmap().String())
	if err != nil {
		return WhoIs{}, err
	}
	return ParseWhoIs([]byte(out))
}

// ParseWhoIs reads the output of `tailscale whois --json`.
func ParseWhoIs(data []byte) (WhoIs, error) {
	var w WhoIs
	if err := json.Unmarshal(data, &w); err != nil {
		return WhoIs{}, fmt.Errorf("reading tailscale whois: %w", err)
	}
	if w.Node == nil || w.UserProfile == nil {
		return WhoIs{}, fmt.Errorf("reading tailscale whois: no node or user in %s", strings.TrimSpace(string(data)))
	}
	return w, nil
}
