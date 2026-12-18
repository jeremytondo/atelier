package fleet

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/transfer"
)

const TransferMethod = "transfer.start"

type TransferParams struct {
	Source      string `json:"source" doc:"File or directory under an approved read root. Use ~/path, an absolute path or HOST:~/path."`
	Destination string `json:"destination" doc:"Exact new name under an approved write root. The parent must exist. Use ~/path, an absolute path or HOST:~/path."`
	Recursive   bool   `json:"recursive,omitempty" doc:"Copy a directory tree, including hidden files and empty directories."`
	Overwrite   bool   `json:"overwrite,omitempty" doc:"Replace an existing file or entire directory of the same type. Never merge."`
}

var TransferHelp = fmt.Sprintf(`Enable fleet on all participating servers. Select two distinct hosts from
host.list. Omit HOST: for the local coordinator.
Both hosts must approve paths in ~/.config/atelier/transfers.json (mode 0600).
For example, {"read":["~/outbox","~/inbox"],"write":["~/inbox"]} allows
sending from either directory and receiving inside inbox. Create the directories
first. Symlinks, hard links and special files are refused. The destination pulls
directly from the source on tailnet TCP %d. Keep source files stable during the copy.
Files are created with mode 0600 and directories with 0700. Source permissions,
timestamps and other metadata are not copied. A crash or uncertain overwrite
can leave a private .atelier-transfer-* directory beside the destination.
Inspect it for recovery before removing it.`, transfer.Port)

func (f *manager) registerTransfers(r *rpc.Registry) {
	job.RegisterStart[transfer.Result](r, rpc.Spec{
		Name: TransferMethod, Summary: "Copy a file or directory directly between two Atelier hosts.",
		Description: TransferHelp,
		Notes:       []string{"Returns a coordinator job. Follow job.get or job.wait here. Cancel before publication with job.cancel. Success means the complete result was published after SHA-256 verification. Never automatically retry an unknown result."},
		LocalOnly:   true, Capability: capability, Safety: rpc.Mutating,
		Examples: []rpc.Example{
			{Title: "Send a file", Params: TransferParams{Source: "~/outbox/sample.bin", Destination: "vm4:~/inbox/sample.bin"}, Result: job.ExampleStart(TransferMethod)},
			{Title: "Copy a tree from a third host", Params: TransferParams{Source: "workstation:~/outbox/tree", Destination: "vm4:~/inbox/tree", Recursive: true}, Result: job.ExampleStart(TransferMethod)},
		},
	}, f.startTransfer)
}

// SplitTransferPath treats a colon only in the first component as a host separator.
func SplitTransferPath(path string) (string, string) {
	if host, name, ok := strings.Cut(path, ":"); ok && !strings.Contains(host, "/") {
		return host, name
	}
	return Self, path
}

func (f *manager) startTransfer(_ context.Context, p TransferParams) (job.Snapshot, error) {
	src, err := f.participant(p.Source)
	if err != nil {
		return job.Snapshot{}, err
	}
	dst, err := f.participant(p.Destination)
	if err != nil {
		return job.Snapshot{}, err
	}
	if src.Node == dst.Node {
		return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, "select two distinct hosts")
	}
	return f.jobs.Start(TransferMethod, func(ctx context.Context, o *job.Job) (any, error) {
		return transfer.Copy(ctx, o, src, dst, p.Recursive, p.Overwrite)
	})
}

func (f *manager) participant(path string) (transfer.Participant, error) {
	var p transfer.Participant
	name, path := SplitTransferPath(path)
	if name == All || !(strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "/")) {
		return p, rpc.NewError(rpc.CodeBadRequest, "use [HOST:]~/path or [HOST:]/absolute/path")
	}
	members, err := f.selectMembers([]string{name})
	if err != nil {
		return p, err
	}
	m := members[0].ListEntry
	if _, gap := f.memberCaller(m); gap != "" || m.NodeID == "" || m.InstanceID == "" || !f.unique(m) {
		return p, rpc.NewError(rpc.CodeUnavailable, "select online hosts with distinct verified identities. Check host.list")
	}
	p.Node, p.Path, p.Instance = m.NodeID, path, m.InstanceID
	p.Check = func(ctx context.Context) bool {
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		_, gap := f.memberCaller(m)
		return gap == "" && f.fresh(ctx, m, false) == ""
	}
	p.Dial = func(ctx context.Context) (*websocket.Conn, error) {
		endpoint := f.socket
		if !m.Self {
			// Pin the numeric address independently of DNS. The HTTP handshake
			// also requires the original host and node, then the original instance.
			u, err := url.Parse(m.Endpoint)
			if err != nil || u.Scheme != "http" || u.Port() == "" {
				return nil, rpc.NewError(rpc.CodeRefused, "invalid tailnet endpoint")
			}
			ip, err := f.network.PeerIP(ctx, m.NodeID)
			if err != nil {
				return nil, err
			}
			endpoint = "http://" + net.JoinHostPort(ip.String(), u.Port())
		}
		t, err := client.Endpoint(ctx, endpoint)
		if err != nil {
			return nil, err
		}
		t.HostID = m.HostID
		if !m.Self {
			t.NodeID = m.NodeID
		}
		c := client.New(t)
		defer c.Close()
		return c.Transfer(ctx)
	}
	return p, nil
}
