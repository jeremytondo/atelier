package mactest

import (
	"crypto/rand"
	_ "embed"
	"html/template"
	"net/http"
	"net/netip"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

type jumpStatus struct {
	ReservedHere bool `json:"-"` // Only the owner's page knows which device is asking.

	Recovery    string     `json:"recovery,omitempty"`
	State       string     `json:"state" doc:"pending, preparing, ready, busy, rechecking, closing or validating. A busy viewer is never queued. Use the owner page for handoff."`
	Attempt     string     `json:"attempt,omitempty" doc:"Private attempt ID for deduplicating ready notices."`
	Verified    *artifact  `json:"verified_artifact,omitempty"`
	Permissions []string   `json:"permissions,omitempty"`
	Expires     *time.Time `json:"expires_at,omitempty"`
	Host        string     `json:"host,omitempty"`
	Port        int        `json:"port,omitempty"`
}

func (h *host) jumpStatus(req preparation) jumpStatus {
	return h.jumpStatusFor(req, "")
}

func (h *host) jumpStatusFor(req preparation, node string) jumpStatus {
	h.admission.Lock()
	defer h.admission.Unlock()
	if h.installing != req.ID {
		db, err := h.records()
		if err != nil {
			return jumpStatus{State: "pending", Recovery: err.Message}
		}
		return jumpStatus{State: "pending", Recovery: h.cleanupAdvice(db)}
	}
	if h.jump == nil || h.disconnect == nil {
		return jumpStatus{State: "validating"}
	}
	j := h.jump
	j.mu.Lock()
	defer j.mu.Unlock()
	out := jumpStatus{State: "preparing", Attempt: j.attempt}
	if j.closed || j.finishing || !j.expires.IsZero() && !time.Now().Before(j.expires) {
		out.State = "closing"
	} else if j.paused || j.s.ConsoleAddress() != j.endpoint {
		out.State = "rechecking"
	} else if j.listener != nil {
		ap, err := netip.ParseAddrPort(j.listener.Addr().String())
		if err == nil {
			out.State = "ready"
			out.ReservedHere = node != "" && node == server.PersonalNode(j.controller)
			if j.current != nil {
				out.State = "busy"
			}
			out.Host, out.Port = ap.Addr().String(), int(ap.Port())
			out.Expires, out.Verified, out.Permissions = new(j.expires), j.request.Artifact, j.request.Permissions
		}
	}
	return out
}

//go:embed jump.html
var jumpHTML string
var jumpPage = template.Must(template.New("controls").Parse(jumpHTML))

func (h *host) jumpControl(s *server.Server, w http.ResponseWriter, r *http.Request, ref requestRef, req preparation, cfg policy) {
	ctx := r.Context()
	if r.Header.Get("Upgrade") != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method == "POST" {
		// The server already requires a single exact Origin and Host. Never
		// act on navigation, prefetch, a form or a cross-origin request.
		if !s.ConsoleAuthorized(ctx) {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Atelier-Action") {
		case "start":
			j := newJumpSession(s, h, ctx, cfg, req, r.Host)
			v := &viewer{jump: j, ctx: j.ctx, end: j.stop, policy: cfg, reauthorize: j.authorized}
			if _, err := h.startAttendance(ctx, s.Jobs(), ref, v); err != nil {
				j.stop()
				message := "Check the Mac slot, pending request and cleanup before retrying."
				if status := h.jumpStatus(req); status.Recovery != "" {
					message = status.Recovery
				} else if status.State != "pending" {
					message = "Preparation is already active. Refresh for status."
				} else if e, ok := err.(*rpc.Error); ok && e.Message == slotBusy {
					message = slotBusy
				}
				http.Error(w, message, http.StatusConflict)
				return
			}
		case "handoff":
			h.admission.Lock()
			// WhoIs may have taken several seconds since the device list was checked.
			current, valid := h.policy()
			ok := valid && ctx.Err() == nil && current.equal(cfg) && h.installing == ref.ID &&
				h.disconnect != nil && h.jump != nil && h.jump.endpoint == r.Host &&
				cfg.equal(h.jump.cfg) && h.jump.handoff(ctx, r.Header.Get("Atelier-Attempt"))
			h.admission.Unlock()
			if !ok {
				http.Error(w, "Refresh and check this attempt.", http.StatusConflict)
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	nonce := rand.Text()
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; style-src 'nonce-"+nonce+"'; script-src 'nonce-"+nonce+"'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	jumpPage.Execute(w, struct {
		Nonce   string
		Request preparation
		Status  jumpStatus
	}{nonce, req, h.jumpStatusFor(req, server.PersonalNode(ctx))})
}
