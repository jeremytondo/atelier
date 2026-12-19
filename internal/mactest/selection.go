package mactest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

type readiness struct {
	Host   string `json:"host,omitempty"`
	HostID string `json:"host_id,omitempty"`
	Image  string `json:"image,omitempty"`
	Slots  int    `json:"available_slots"`
	Busy   bool   `json:"busy"`
	Reason string `json:"reason,omitempty"`
}
type selection struct {
	Selected *readiness  `json:"selected,omitempty" doc:"Live preflight only. Pin host_id and image on mac_test.run. Failure to start never selects another host."`
	Checked  []readiness `json:"checked"`
}
type target struct {
	Host string `json:"host,omitempty" doc:"Exact fleet member or @self. Omit to prefer this Mac, then the first eligible online peer."`
}

func (h *host) registerSelection(s *server.Server) {
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.ready", Summary: "Check this host's session policy, stopped image, resources and single slot without booting.", Safety: rpc.ReadOnly, Examples: []rpc.Example{{Title: "Live readiness", Params: struct{}{}}}}, func(ctx context.Context, _ struct{}) (readiness, error) {
		return h.ready(ctx), nil
	})
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.select", Summary: "Find a live, eligible Mac for one disposable app test.", Safety: rpc.ReadOnly, LocalOnly: true, Examples: []rpc.Example{{Title: "Prefer local", Params: target{}}}}, func(ctx context.Context, t target) (selection, error) {
		return h.selectHost(ctx, s.Registry(), t.Host), nil
	})
}

func (h *host) selectHost(ctx context.Context, reg *rpc.Registry, name string) selection {
	out := selection{Checked: []readiness{}}
	add := func(host string, r readiness) bool {
		r.Host = host
		out.Checked = append(out.Checked, r)
		if r.Slots == 1 && !r.Busy && r.HostID != "" && validImage(r.Image) && r.Reason == "" {
			out.Selected = &r
			return true
		}
		return false
	}
	if name == "" || name == "@self" {
		if add("@self", h.ready(ctx)) || name != "" {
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
			add("@self", h.ready(ctx))
			return out
		}
		r := readiness{Reason: "offline, stale or ambiguous peer. Refresh host.list"}
		if !m.Stale && m.Status == fleet.Online && m.HostID != "" && m.NodeID != "" {
			args, _ := json.Marshal(fleet.CallParams{Hosts: []string{m.Host}, Method: "mac_test.ready"})
			probe, stop := context.WithTimeout(ctx, 8*time.Second)
			reply, err := reg.Call(probe, "host.call", args)
			stop()
			var live readiness
			if err != nil || json.Unmarshal(reply, &live) != nil || live.HostID != m.HostID {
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

func (h *host) ready(ctx context.Context) readiness {
	h.admission.Lock()
	defer h.admission.Unlock()
	r, base, _ := h.sessionBase(ctx)
	if base != nil {
		base.close()
	}
	return r
}

// The local owner opts in to a specific installed digest. A peer also
// needs an exact stable personal node grant. Never trust a request field.
func (h *host) sessionBase(ctx context.Context) (readiness, *vmFiles, *imageManifest) {
	r := readiness{HostID: h.id}
	refuse := func(reason string) (readiness, *vmFiles, *imageManifest) { r.Reason = reason; return r, nil, nil }
	if !h.supported {
		return refuse("requires an Apple silicon Mac")
	}
	p, ok := h.policy()
	node := server.PersonalNode(ctx)
	if !ok || node == "" || node != "@self" && p.Peer != node || !validImage(p.SessionImage) || p.Base != (policy{Image: p.SessionImage}).destination() {
		return refuse("sessions unavailable. Ask the owner to select an approved session_image and grant this node")
	}
	r.Image = p.SessionImage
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
		return refuse("prepare private ~/atelier-mac-test/apps and evidence directories")
	}
	manifest := h.manifest(p.SessionImage)
	if manifest == nil {
		return refuse("missing or invalid offline manifest. Check the selected digest and local pull")
	}
	current, failure := h.prepare(ctx)
	if failure != nil {
		return refuse(failure.Message)
	}
	if current != p || ctx.Err() != nil {
		return refuse("policy changed or preflight expired")
	}
	base := lockBase(filepath.Join(root, "vms", p.Base))
	if base == nil {
		return refuse("check the selected base is present, stopped and standalone")
	}
	r.Slots = 1
	return r, base, manifest
}

func (h *host) privateExchange() bool {
	for _, name := range []string{"", "apps", "evidence"} {
		st := ownedDirStat(filepath.Join(h.home, "atelier-mac-test", name))
		if st == nil || st.Mode&0077 != 0 {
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
	f, err := openMember(root, (policy{Image: image}).destination()+".json")
	if err != nil {
		return nil
	}
	defer f.Close()
	return readManifest(f, image)
}

// Retain only digest-verified manifest bytes for offline verification.
// A failed or interrupted pull must never overwrite another digest.
func (h *host) retainManifest(image string, data []byte) bool {
	if h.manifest(image) != nil {
		return true
	}
	path := filepath.Join(filepath.Dir(h.workspace), (policy{Image: image}).destination()+".json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	_, err = f.Write(data)
	ok := err == nil && f.Sync() == nil
	return f.Close() == nil && ok && h.manifest(image) != nil
}
