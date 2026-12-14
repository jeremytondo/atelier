// Package tailscale reads Tailscale's state. Joining the tailnet and making
// a user its operator need root, so setup runs `tailscale up` and `tailscale
// set --operator` itself, through sudo.
package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/jeremytondo/atelier/internal/command"
)

// Status is the part of `tailscale status --json` Atelier reads.
type Status struct {
	// BackendState is Running once the machine is on the tailnet; otherwise
	// NoState, NeedsLogin, NeedsMachineAuth, Stopped or Starting.
	BackendState string
	// MagicDNSSuffix is the tailnet's MagicDNS domain, such as
	// tailnet.ts.net, or empty when MagicDNS is off.
	MagicDNSSuffix string
	Self           *Node
	// Peer maps node keys to the other machines on the tailnet.
	Peer map[string]*Node
	// User maps user IDs, in decimal, to their profiles.
	User map[string]UserProfile
}

// Node is a machine on the tailnet.
type Node struct {
	// ID is the node's stable ID, which `tailscale whois --json` calls
	// StableID.
	ID       string
	HostName string
	// DNSName is the node's MagicDNS name, with a trailing dot.
	DNSName string
	// TailscaleIPs are the node's tailnet addresses.
	TailscaleIPs []string
	UserID       int64
	// OS is the node's operating system as Tailscale names it: linux,
	// macOS, windows, iOS, android and so on.
	OS string
	// Online is whether the node is connected to the tailnet now. Tailscale
	// doesn't report it for Self.
	Online bool
	// Tags are the node's ACL tags. A tagged node belongs to no user.
	Tags []string
	// ShareeNode is whether the node was shared into this tailnet from
	// another.
	ShareeNode bool
}

// UserProfile is a tailnet user.
type UserProfile struct {
	ID          int64
	LoginName   string
	DisplayName string
}

// MacAppCommand is the tailscale command inside Tailscale's Mac app.
const MacAppCommand = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// beCLI is the variable that has Tailscale's Mac app binary act as its
// command line, as Tailscale's CLI docs give it for scripts. The binary is
// both the app and its CLI, and otherwise guesses which to be from the
// terminal and its parent process; under Atelier.app's launchd agent, with
// no TERM, it starts its GUI and prints "The Tailscale GUI failed to start"
// where its JSON should be.
const beCLI = "TAILSCALE_BE_CLI"

// Command is the tailscale command to run. On macOS with Tailscale's app
// installed it's the app's own binary, whatever PATH holds, so every Mac
// runs the same one: its /usr/local/bin/tailscale launcher is optional, and
// a tailscale from elsewhere may not talk to the app's daemon. It then sets
// TAILSCALE_BE_CLI in this process's environment, so every tailscale
// command run from here inherits it. Anywhere else it's tailscale, from
// PATH.
func Command() string {
	name := pickCommand(runtime.GOOS, func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	})
	if name == MacAppCommand {
		os.Setenv(beCLI, "true")
	}
	return name
}

func pickCommand(goos string, exists func(string) bool) string {
	if goos == "darwin" && exists(MacAppCommand) {
		return MacAppCommand
	}
	return "tailscale"
}

// ReadStatus runs `tailscale status --json`. Any user can ask.
func ReadStatus(ctx context.Context) (Status, error) {
	out, err := command.Output(ctx, Command(), "status", "--json")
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
	// A tagged node belongs to no user, whatever its UserID says.
	if s.Self == nil || len(s.Self.Tags) > 0 {
		return UserProfile{}, false
	}
	owner, ok := s.User[strconv.FormatInt(s.Self.UserID, 10)]
	if !ok || owner.ID <= 0 || owner.ID != s.Self.UserID || owner.LoginName == "" || owner.LoginName == "tagged-devices" {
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

// Operator returns the user tailscaled lets change its settings, Serve's
// among them, without root: OperatorUser in `tailscale debug prefs`, or ""
// when there's none. Any user can ask.
func Operator(ctx context.Context) (string, error) {
	out, err := command.Output(ctx, Command(), "debug", "prefs")
	if err != nil {
		return "", err
	}
	return ParseOperator([]byte(out))
}

// ParseOperator reads OperatorUser from the output of `tailscale debug
// prefs`.
func ParseOperator(data []byte) (string, error) {
	var prefs struct{ OperatorUser string }
	if err := json.Unmarshal(data, &prefs); err != nil {
		return "", fmt.Errorf("reading tailscale debug prefs: %w", err)
	}
	return prefs.OperatorUser, nil
}

// OwnedPeers returns the known peers the user who owns this node also
// owns, sorted by MagicDNS name. Tagged nodes, which no user owns, and nodes
// shared in from another tailnet are left out, as is everything when this
// node itself has no owner.
func (s Status) OwnedPeers() []*Node {
	if _, ok := s.Owner(); !ok {
		return nil
	}
	var nodes []*Node
	for _, n := range s.Peer {
		if n == nil || n.ShareeNode || len(n.Tags) > 0 || n.UserID != s.Self.UserID {
			continue
		}
		nodes = append(nodes, n)
	}
	slices.SortFunc(nodes, func(a, b *Node) int { return strings.Compare(a.DNSName, b.DNSName) })
	return nodes
}
