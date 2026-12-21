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
	Denials              map[string]string   `json:"denials,omitempty" doc:"Checks denied on this image by verified artifact SHA-256. Different builds still require fresh checks."`
	Revision             int                 `json:"api_revision,omitempty"`
	State                string              `json:"state,omitempty" doc:"Project preflight: ready, prepare, refresh, busy, offline or incompatible."`
	Next                 string              `json:"next_step,omitempty"`
	IdentityMatched      bool                `json:"identity_matched,omitempty" doc:"Supplied metadata matches policy. The ZIP is still unverified."`
	AllowStandardNetwork bool                `json:"allow_standard_network" doc:"Whether the owner permits standard Tart networking. Omitting network requests standard. When false, mac_test.start requires explicit offline."`
	Permissions          permissionMode      `json:"permissions,omitempty" doc:"Mode checked by this preflight. Pin it with image on mac_test.start."`
	Approval             string              `json:"approval,omitempty" doc:"Exact preapproved name checked for this caller. Pin it on mac_test.start."`
	Choices              map[string]approval `json:"choices,omitempty" doc:"Installed digests by short name while idle. Clean has no grants. Each other entry pins team_id, bundle_id and required checks. Member hashes and guest grants are checked on start."`
	TeamID               string              `json:"team_id,omitempty"`
	BundleID             string              `json:"bundle_id,omitempty"`
	Host                 string              `json:"host,omitempty"`
	HostID               string              `json:"host_id,omitempty"`
	Image                string              `json:"image,omitempty"`
	Slots                int                 `json:"available_slots"`
	Busy                 bool                `json:"busy"`
	Reason               string              `json:"reason,omitempty"`
}
type selection struct {
	Selected *readiness  `json:"selected,omitempty" doc:"Live preflight only. Pin host_id, permissions, approval and image on mac_test.start. Failure to start never selects another host."`
	Checked  []readiness `json:"checked"`
}
type target struct {
	modeParams
	Host string `json:"host,omitempty" doc:"Exact fleet member or @self. Omit to prefer this Mac, then the first eligible online peer."`
}

func (h *host) registerSelection(s *server.Server) {
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.ready", Summary: "Check permissions, network policy, stopped image, resources and single slot without booting.", Safety: rpc.ReadOnly, Examples: []rpc.Example{{Title: "Live readiness", Params: struct{}{}}}}, func(ctx context.Context, p modeParams) (readiness, error) {
		if err := p.validate(); err != nil {
			return readiness{}, err
		}
		return h.ready(ctx, p), nil
	})
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.select", Summary: "Find a live Mac for a disposable app test. An eligible Mac may require explicit offline networking.", Safety: rpc.ReadOnly, LocalOnly: true, Examples: []rpc.Example{{Title: "Prefer local", Params: target{}}}}, func(ctx context.Context, t target) (selection, error) {
		if err := t.validate(); err != nil {
			return selection{}, err
		}
		return h.selectHost(ctx, s.Registry(), t.Host, t.modeParams, nil), nil
	})
}

func (h *host) selectHost(ctx context.Context, reg *rpc.Registry, name string, mode modeParams, q *projectTarget) selection {
	out := selection{Checked: []readiness{}}
	add := func(host string, r readiness) bool {
		r.Host = host
		if q != nil {
			q.assess(&r)
		}
		out.Checked = append(out.Checked, r)
		if r.Slots == 1 && r.Permissions == mode.mode() && r.Approval == mode.name() && !r.Busy && r.HostID != "" && validImage(r.Image) && r.Reason == "" {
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
			r.State = "offline"
			r.Reason = "offline, stale or ambiguous peer. Refresh host.list"
		case q != nil && m.APIRevision < rpc.MinRevision("mac_test.preflight") || m.APIRevision < rpc.MinRevision(run) || m.APIMinRevision > rpc.APIRevision:
			r.Reason = "incompatible API revision for guest sessions. Check server.status"
		default:
			params, _ := json.Marshal(mode)
			args, _ := json.Marshal(fleet.CallParams{Hosts: []string{m.Host}, Method: "mac_test.ready", Params: params})
			probe, stop := context.WithTimeout(ctx, 8*time.Second)
			reply, err := reg.Call(probe, "host.call", args)
			stop()
			var live readiness
			if err != nil || json.Unmarshal(reply, &live) != nil || live.HostID != m.HostID || live.Slots == 1 && !live.matches(mode) {
				r.State = "offline"
				r.Reason = "live identity or readiness unavailable. Check host.list, version and access"
			} else if q != nil && live.Revision < rpc.MinRevision("mac_test.preflight") {
				r.Reason = "incompatible live API revision. Refresh host.list and upgrade the Mac"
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

func (r readiness) matches(mode modeParams) bool {
	if r.Permissions != mode.mode() || r.Approval != mode.name() {
		return false
	}
	if r.Permissions == clean {
		a := r.Choices["clean"]
		return r.TeamID == "" && r.BundleID == "" && a.Image == r.Image && a.TeamID == "" && a.BundleID == "" && len(a.Checks) == 0
	}
	a := r.Choices[r.Approval]
	return a.valid() && a.Image == r.Image && a.TeamID == r.TeamID && a.BundleID == r.BundleID
}

func validImage(image string) bool { return registryImage(image) || localImage(image) }
func localImage(image string) bool {
	return strings.HasPrefix(image, localPrefix) && digest.MatchString(strings.TrimPrefix(image, localPrefix))
}
func registryImage(image string) bool {
	return strings.HasPrefix(image, imagePrefix) && digest.MatchString(strings.TrimPrefix(image, imagePrefix))
}

func (h *host) ready(ctx context.Context, mode modeParams) readiness {
	h.admission.Lock()
	defer h.admission.Unlock()
	p, err := h.sessionPolicy(ctx)
	if err != nil {
		return readiness{Revision: rpc.APIRevision, HostID: h.id, Reason: err.Message}
	}
	r, base, _ := h.sessionBase(ctx, mode, p, true)
	if base != nil {
		base.close()
	}
	return r
}

// The local owner opts in to a specific installed digest. A peer also
// needs an exact stable personal node grant. Never trust a request field.
func (h *host) sessionPolicy(ctx context.Context) (policy, *rpc.Error) {
	if !h.supported {
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "requires an Apple silicon Mac")
	}
	p, ok := h.policy()
	node := server.PersonalNode(ctx)
	if !ok || node == "" || node != "@self" && p.Peer != node || p.SessionImage == "" {
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "sessions unavailable. Ask the owner to select an approved session_image and grant this node")
	}
	return p, nil
}

func (h *host) sessionBase(ctx context.Context, mode modeParams, p policy, discover bool) (readiness, *vmFiles, *imageManifest) {
	r := readiness{Revision: rpc.APIRevision, HostID: h.id}
	refuse := func(reason string) (readiness, *vmFiles, *imageManifest) { r.Reason = reason; return r, nil, nil }
	r.Permissions, r.Approval = mode.mode(), mode.name()
	choice := approval{Image: p.SessionImage}
	selected := "clean"
	if r.Permissions == preapproved {
		selected = r.Approval
		choice = p.Approvals[r.Approval]
	}
	r.Image, r.TeamID, r.BundleID = choice.Image, choice.TeamID, choice.BundleID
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
	current, failure := h.prepare(ctx)
	if failure != nil {
		return refuse(failure.Message)
	}
	if !current.equal(p) || ctx.Err() != nil {
		return refuse("policy changed or preflight expired")
	}
	db, recordErr := h.records()
	if selected != "clean" && recordErr != nil {
		return refuse(recordErr.Message)
	}
	r.AllowStandardNetwork = p.AllowStandardNetwork
	if discover {
		r.Choices = make(map[string]approval)
		installed := func(name string, a approval) {
			if name == selected {
				return
			}
			m := h.manifest(a.Image)
			if m == nil || localImage(a.Image) && !m.Local.matches(p, name) {
				return
			}
			if base := lockBase(filepath.Join(root, "vms", destination(a.Image))); base != nil {
				base.close()
				r.Choices[name] = a
			}
		}
		installed("clean", approval{Image: p.SessionImage})
		for name, a := range p.Approvals {
			if recordErr == nil {
				installed(name, a)
			}
		}
	}
	if selected != "clean" {
		if p.Console != nil {
			rule, configured := p.Console.Projects[selected]
			if previous, ok := db.Active[selected]; ok && configured {
				if changed := rule.changes(previous.Rule); changed != "" {
					r.State = "refresh"
					return refuse("owner project rule changed: " + changed)
				}
			}
		}
		r.Denials = db.Denials[r.Image]
	}
	if r.Image == "" {
		return refuse("approval unavailable. Check the exact name with mac_test.ready or ask the owner to prepare a separate digest")
	}
	manifest := h.manifest(r.Image)
	if manifest == nil {
		if selected != "clean" && r.Choices["clean"].Image != "" {
			r.State = "refresh"
		}
		return refuse("missing or invalid offline manifest. Check mode 0600, the selected digest and local pull")
	}
	if localImage(r.Image) && !manifest.Local.matches(p, selected) {
		r.State = "refresh"
		return refuse("local candidate clean base, name, signing identity or permission checks changed")
	}
	path := filepath.Join(root, "vms", destination(r.Image))
	base := lockBase(path)
	if base == nil {
		if selected != "clean" && r.Choices["clean"].Image != "" && absent(path) {
			r.State = "refresh"
			return refuse("named VM is missing. Restore its verified digest or prepare a fresh candidate")
		}
		return refuse("check the selected base is present, stopped and standalone")
	}
	if discover {
		// Report the selected choice from the same lock that made it ready.
		r.Choices[selected] = choice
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
