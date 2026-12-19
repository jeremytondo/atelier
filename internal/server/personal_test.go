package server

import (
	"context"
	"testing"
)

func TestPersonalNodeUsesVerifiedBinding(t *testing.T) {
	for _, admission := range []Admission{TailscaleOwner, TailscaleManager, TailscaleNotify} {
		caller := Caller{Admission: admission, Node: "display-name"}
		ctx := withCall(t.Context(), Call{Caller: caller})
		if PersonalNode(ctx) != "" {
			t.Fatal("accepted metadata alone")
		}
		ctx = context.WithValue(ctx, connWhoKey{}, &connWho{verdict: verdict{caller: caller, binding: tailnetBinding{peer: "n123"}}})
		want := ""
		if admission == TailscaleOwner {
			want = "n123"
		}
		if got := PersonalNode(ctx); got != want {
			t.Fatalf("%v: got %q", admission, got)
		}
	}
}
