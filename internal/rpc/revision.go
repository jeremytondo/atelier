package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
)

// APIRevision grows when the API gains something clients may depend on.
// Keep revision 10 for existing clients and providers. Revision 12 protects the new
// connected default from callers and relays that assume offline guests.
const (
	APIRevision    = 15
	APIMinRevision = 10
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

// MinRevision is the oldest wire contract that can dispatch method.
// A revision 10 relay would otherwise lend its own revision to an
// unversioned caller because it does not recognize these as mutations.
func MinRevision(method string) int {
	switch method {
	case "mac_test.console", "mac_test.preflight", "mac_test.inventory", "mac_test.attend", "mac_test.prepare", "mac_test.cancel_preparation", "mac_test.remove_image":
		return 13
	case "mac_test.start", "mac_test.exec", "mac_test.capture", "mac_test.stop":
		return 12
	case "vm.create", "vm.start", "vm.stop", "vm.save", "vm.extend", "vm.exec", "vm.write", "vm.input", "vm.delete", "vm.delete_image":
		return 15
	}
	return APIMinRevision
}

// CallTarget lets clients select a contract for the change inside host.call.
// The relay validates the actual request and forbids nested forwarding.
func CallTarget(method string, params json.RawMessage) (string, json.RawMessage) {
	if method == "host.call" {
		var call struct {
			Method string
			Params json.RawMessage
		}
		if json.Unmarshal(params, &call) == nil && call.Method != "" {
			return call.Method, call.Params
		}
	}
	return method, params
}

// DiscoveryRevision keeps forwarded help within the caller's contract.
// Calls originating here have no incoming revision.
func DiscoveryRevision(ctx context.Context, revision int) int {
	if caller, ok := ctx.Value(revisionKey{}).(int); ok {
		if caller > APIRevision {
			return 0
		}
		return min(caller, revision)
	}
	return revision
}

// CheckRevision also applies to the caller of a relay, before the relay
// opens a new request with its own revision.
func CheckRevision(ctx context.Context, method string) *Error {
	rev, _ := ctx.Value(revisionKey{}).(int)
	minimum := MinRevision(method)
	if rev < minimum || rev > APIRevision {
		return Errorf(CodeNotSupported, "%s requires a compatible API revision (%d–%d). Update the client. Independent clients must send %s: %d on POST /rpc or the GET /ws handshake", method, minimum, APIRevision, RevisionHeader, APIRevision)
	}
	return nil
}

var RevisionNote = fmt.Sprintf("Check server.status first. Send %s: %d on POST /rpc or the GET /ws handshake. An absent or incompatible client revision fails with not_supported before any change.", RevisionHeader, APIRevision)

// ChangesState covers built-in actions outside the job acceptance protocol.
// A generic call or relay must also check compatibility before these writes.
func ChangesState(method string) bool {
	switch method {
	case "vm.extend", "vm.exec", "vm.write", "vm.input", "vm.delete", "vm.delete_image", "mac_test.prepare", "mac_test.cancel_preparation", "mac_test.remove_image", "mac_test.exec", "mac_test.capture", "mac_test.stop", "job.cancel", "rex.focus", "mac.notify", "mac.app.open", "mac.window.focus", "mac.window.cycle", "mac.window.move", "mac.window.arrange", "mac.space.focus", "mac.space.next", "mac.space.previous", "mac.space.move", "mac.space.shift", "mac.desktop.create", "mac.desktop.delete", "mac.quick_app.toggle", "mac.config.init", "mac.config.reload":
		return true
	}
	return false
}
