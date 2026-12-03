// Package tailscale reads Tailscale's state. Joining the tailnet needs root,
// so setup runs `tailscale up` itself, through sudo.
package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/jeremytondo/atelier/internal/command"
)

// Status is the part of `tailscale status --json` Atelier reads.
type Status struct {
	// BackendState is Running once the machine is on the tailnet; otherwise
	// NoState, NeedsLogin, NeedsMachineAuth, Stopped or Starting.
	BackendState string
	Self         *Node
	// User maps user IDs, in decimal, to their profiles.
	User map[string]UserProfile
}

// Node is a machine on the tailnet.
type Node struct {
	HostName string
	// DNSName is the node's MagicDNS name, with a trailing dot.
	DNSName string
	UserID  int64
}

// UserProfile is a tailnet user.
type UserProfile struct {
	ID          int64
	LoginName   string
	DisplayName string
}

// ReadStatus runs `tailscale status --json`. Any user can ask.
func ReadStatus(ctx context.Context) (Status, error) {
	out, err := command.Output(ctx, "tailscale", "status", "--json")
	if err != nil {
		return Status{}, err
	}
	return ParseStatus([]byte(out))
}

// ParseStatus reads the output of `tailscale status --json`.
func ParseStatus(data []byte) (Status, error) {
	var status Status
	if err := json.Unmarshal(data, &status); err != nil {
		return Status{}, fmt.Errorf("reading tailscale status: %w", err)
	}
	return status, nil
}

// Running reports whether the machine is on the tailnet.
func (s Status) Running() bool {
	return s.BackendState == "Running"
}

// Owner returns the user who owns this node, which a tagged node has none of.
func (s Status) Owner() (UserProfile, bool) {
	if s.Self == nil {
		return UserProfile{}, false
	}
	owner, ok := s.User[strconv.FormatInt(s.Self.UserID, 10)]
	if !ok || owner.LoginName == "" || owner.LoginName == "tagged-devices" {
		return UserProfile{}, false
	}
	return owner, true
}

// Joined reports whether the machine is on the tailnet. Any user can ask.
func Joined(ctx context.Context) (bool, error) {
	status, err := ReadStatus(ctx)
	if err != nil {
		return false, err
	}
	return status.Running(), nil
}
