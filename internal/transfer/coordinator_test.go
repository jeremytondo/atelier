package transfer

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestUnsupportedTransferPeer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private peer detail", http.StatusNotFound)
	}))
	defer srv.Close()
	target, err := client.Endpoint(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	defer c.Close()
	p := Participant{Dial: c.Transfer}
	_, _, err = p.prepare(t.Context(), "peer", source, false, false)
	if err == nil || rpc.AsError(err).Data.Code != rpc.CodeNotSupported || strings.Contains(err.Error(), "private peer detail") {
		t.Fatalf("unexpected handshake diagnostic: %v", err)
	}
}
