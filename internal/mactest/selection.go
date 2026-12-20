package mactest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

type readiness struct {
	Permissions permissionMode   `json:"permissions,omitempty" doc:"Mode checked by this preflight. Pin it with image on mac_test.start."`
	Choices     []permissionMode `json:"choices,omitempty" doc:"Installed permission choices for this caller while idle. Checks stopped bases and manifests. Full member hashes and guest grants are checked on start."`
	Preapproved approval         `json:"preapproved,omitzero" doc:"Owner-approved signing identity and distinct digest, when configured."`
	Host        string           `json:"host,omitempty"`
	HostID      string           `json:"host_id,omitempty"`
	Image       string           `json:"image,omitempty"`
	Slots       int              `json:"available_slots"`
	Busy        bool             `json:"busy"`
	Reason      string           `json:"reason,omitempty"`
}
type selection struct {
	Selected *readiness  `json:"selected,omitempty" doc:"Live preflight only. Pin host_id and image on mac_test.start. Failure to start never selects another host."`
	Checked  []readiness `json:"checked"`
}
type target struct {
	modeParams
	Host string `json:"host,omitempty" doc:"Exact fleet member or @self. Omit to prefer this Mac, then the first eligible online peer."`
}

func (h *host) registerSelection(s *server.Server) {
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.ready", Summary: "Check this host's session policy, stopped image, resources and single slot without booting.", Safety: rpc.ReadOnly, Examples: []rpc.Example{{Title: "Live readiness", Params: struct{}{}}}}, func(ctx context.Context, p modeParams) (readiness, error) {
		return h.ready(ctx, p.mode()), nil
	})
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.select", Summary: "Find a live, eligible Mac for one disposable app test.", Safety: rpc.ReadOnly, LocalOnly: true, Examples: []rpc.Example{{Title: "Prefer local", Params: target{}}}}, func(ctx context.Context, t target) (selection, error) {
		return h.selectHost(ctx, s.Registry(), t.Host, t.mode()), nil
	})
}

func (h *host) selectHost(ctx context.Context, reg *rpc.Registry, name string, mode permissionMode) selection {
	out := selection{Checked: []readiness{}}
	add := func(host string, r readiness) bool {
		r.Host = host
		out.Checked = append(out.Checked, r)
		if r.Slots == 1 && r.Permissions == mode && !r.Busy && r.HostID != "" && validImage(r.Image) && r.Reason == "" {
			out.Selected = &r
			return true
		}
		return false
	}
	if name == "" || name == "@self" {
		if add("@self", h.ready(ctx, mode)) || name != "" {
			return out
		}
	}
	raw, err := reg.Call(ctx, "host.list", json.RawMessage("{}"))
	var inv fleet.Inventory
	if err != nil || json.Unmarshal(raw, &inv) != nil {
		add(name, readiness{Reason: "fleet inventory unavailable. Check host.list"})
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, m := range inv.Hosts {
		if name != "" && name != m.Host || m.Self && name == "" {
			continue
		}
		if m.Self {
			add("@self", h.ready(ctx, mode))
			return out
		}
		var r readiness
		switch {
		case m.Stale || m.Status != fleet.Online || m.HostID == "" || m.NodeID == "":
			r.Reason = "offline, stale or ambiguous peer. Refresh host.list"
		case m.APIRevision < rpc.MinRevision(run) || m.APIMinRevision > rpc.APIRevision:
			r.Reason = "incompatible API revision for guest sessions. Check server.status"
		default:
			params, _ := json.Marshal(modeParams{Permissions: mode})
			args, _ := json.Marshal(fleet.CallParams{Hosts: []string{m.Host}, Method: "mac_test.ready", Params: params})
			probe, stop := context.WithTimeout(ctx, 8*time.Second)
			reply, err := reg.Call(probe, "host.call", args)
			stop()
			var live readiness
			if err != nil || json.Unmarshal(reply, &live) != nil || live.HostID != m.HostID || live.Slots == 1 && live.Permissions != mode {
				r.Reason = "live identity or readiness unavailable. Check host.list, version and access"
			} else {
				r = live
			}
		}
		if add(m.Host, r) || name != "" || ctx.Err() != nil {
			return out
		}
	}
	if name != "" {
		add(name, readiness{Reason: "unknown target. Check host.list"})
	}
	return out
}

func validImage(image string) bool {
	return strings.HasPrefix(image, imagePrefix) && digest.MatchString(strings.TrimPrefix(image, imagePrefix))
}

func (h *host) ready(ctx context.Context, mode permissionMode) readiness {
	h.admission.Lock()
	defer h.admission.Unlock()
	r, base, _ := h.sessionBase(ctx, mode, true)
	if base != nil {
		base.close()
	}
	return r
}

// The local owner opts in to a specific installed digest. A peer also
// needs an exact stable personal node grant. Never trust a request field.
func (h *host) sessionBase(ctx context.Context, mode permissionMode, discover bool) (readiness, *vmFiles, *imageManifest) {
	r := readiness{HostID: h.id}
	refuse := func(reason string) (readiness, *vmFiles, *imageManifest) { r.Reason = reason; return r, nil, nil }
	if !h.supported {
		return refuse("requires an Apple silicon Mac")
	}
	p, ok := h.policy()
	node := server.PersonalNode(ctx)
	if !ok || node == "" || node != "@self" && p.Peer != node || p.SessionImage == "" {
		return refuse("sessions unavailable. Ask the owner to select an approved session_image and grant this node")
	}
	r.Permissions, r.Preapproved = mode, p.Preapproved
	switch mode {
	case clean:
		r.Image = p.SessionImage
	case preapproved:
		r.Image = p.Preapproved.Image
	default:
		return refuse("unknown app permission mode")
	}
	if h.active {
		r.Busy = true
		return refuse(slotBusy)
	}
	root := filepath.Dir(h.workspace)
	if ownedDirStat(root) == nil || ownedDirStat(filepath.Join(root, "vms")) == nil {
		return refuse("prepare real owner-controlled ~/.tart and ~/.tart/vms directories")
	}
	if h.capacity == nil || !h.capacity(root) {
		return refuse("require 60 GiB free on the Tart volume, 16 GiB RAM and four logical CPUs")
	}
	if !h.privateExchange() {
		return refuse("prepare mode-0700 ~/atelier-mac-test and its apps and evidence directories")
	}
	if discover {
		for _, choice := range []permissionMode{clean, preapproved} {
			image := p.SessionImage
			if choice == preapproved {
				image = p.Preapproved.Image
			}
			if image == "" || h.manifest(image) == nil {
				continue
			}
			if base := lockBase(filepath.Join(root, "vms", destination(image))); base != nil {
				base.close()
				r.Choices = append(r.Choices, choice)
			}
		}
	}
	if r.Image == "" {
		return refuse("preapproved image unavailable. Ask the owner to prepare and select a separate digest")
	}
	manifest := h.manifest(r.Image)
	if manifest == nil {
		return refuse("missing or invalid offline manifest. Check mode 0600, the selected digest and local pull")
	}
	current, failure := h.prepare(ctx)
	if failure != nil {
		return refuse(failure.Message)
	}
	if current != p || ctx.Err() != nil {
		return refuse("policy changed or preflight expired")
	}
	base := lockBase(filepath.Join(root, "vms", destination(r.Image)))
	if base == nil {
		return refuse("check the selected base is present, stopped and standalone")
	}
	r.Slots = 1
	return r, base, manifest
}

func (h *host) privateExchange() bool {
	return h.privateDirs(unix.R_OK|unix.W_OK|unix.X_OK, "", "apps", "evidence")
}

func (h *host) privateDirs(access uint32, names ...string) bool {
	for _, name := range names {
		path := filepath.Join(h.home, "atelier-mac-test", name)
		st := ownedDirStat(path)
		if st == nil || st.Mode&0777 != 0700 || unix.Access(path, access) != nil {
			return false
		}
	}
	return true
}

func (h *host) manifest(image string) *imageManifest {
	root, err := os.OpenRoot(filepath.Dir(h.workspace))
	if err != nil {
		return nil
	}
	defer root.Close()
	return offlineManifest(root, image)
}
func offlineManifest(root *os.Root, image string) *imageManifest {
	name := destination(image) + ".json"
	f, err := openMember(root, name)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Mode().Perm() != 0600 {
		return nil
	}
	m := readManifest(f, image)
	if !sameDir(root) || !sameMember(root, name, f) {
		return nil
	}
	return m
}
