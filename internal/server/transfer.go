package server

import (
	"context"
	"net/http"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/transfer"
)

// EnableTransfers installs the participant side of transfer.start before
// Start. A tagged receiver can participate without owning a fleet.
func (s *Server) EnableTransfers(home string) transfer.Network {
	s.transferHome = home
	return transfer.Network{Status: s.host.TailscaleStatus, WhoIs: s.whois}
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	call, _ := CallFromContext(r.Context())
	local := call.Caller.Admission == PeerCredentials
	remote := call.Caller.Admission == TailscaleOwner || call.Caller.Admission == TailscaleManager
	// routes has already checked the supplied pins. Require them here.
	if (!local && (!remote || r.Header.Get(rpc.NodeHeader) == "")) || r.Header.Get(rpc.HostHeader) == "" || rpc.CheckRevision(r.Context(), "transfer.start") != nil || !s.trackWS() {
		writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "transfer unavailable"))
		return
	}
	defer s.ws.Done()
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ep := transfer.Endpoint{
		AllowPath: s.transferAccess,
		Network:   transfer.Network{Status: s.host.TailscaleStatus, WhoIs: s.whois},
		Home:      s.transferHome, Instance: s.InstanceID(),
		Check: func(ctx context.Context) bool {
			_, denied := s.recheckTailnet(ctx, true)
			return denied == nil
		},
	}
	ep.Serve(r.Context(), conn)
}

// RestrictTransfers adds application policy to the normal transfers.json
// checks. peer is the independently verified data endpoint.
func (s *Server) RestrictTransfers(allow func(context.Context, string, string, bool, bool) bool) {
	s.transferAccess = allow
}
