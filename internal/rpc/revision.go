package rpc

import (
	"context"
	"fmt"
	"strconv"
)

// APIRevision grows when the API gains something clients may depend on.
// APIMinRevision grows when a contract changes or goes away. Revision 9
// replaces the single fleet.status filter with a shared hosts array.
const (
	APIRevision    = 9
	APIMinRevision = 9
	HostHeader     = "Atelier-Expected-Host"
	NodeHeader     = "Atelier-Expected-Node"
	RevisionHeader = "Atelier-API-Revision"
)

type revisionKey struct{}

// WithClientRevision records the caller's contract for one POST or the
// lifetime of a WebSocket. Ambiguous declarations count as missing.
func WithClientRevision(ctx context.Context, values []string) context.Context {
	var revision int
	if len(values) == 1 {
		if n, err := strconv.Atoi(values[0]); err == nil && strconv.Itoa(n) == values[0] {
			revision = n
		}
	}
	return context.WithValue(ctx, revisionKey{}, revision)
}

// CheckRevision also applies to the caller of a relay, before the relay
// opens a new request with its own revision.
func CheckRevision(ctx context.Context, method string) *Error {
	rev, _ := ctx.Value(revisionKey{}).(int)
	if rev < APIMinRevision || rev > APIRevision {
		return Errorf(CodeNotSupported, "%s requires a compatible API revision (%d–%d). Update the client. Independent clients must send %s: %d on POST /rpc or the GET /ws handshake", method, APIMinRevision, APIRevision, RevisionHeader, APIRevision)
	}
	return nil
}

var RevisionNote = fmt.Sprintf("Check server.status first. Send %s: %d on POST /rpc or the GET /ws handshake. An absent or incompatible client revision fails with not_supported before any change.", RevisionHeader, APIRevision)
