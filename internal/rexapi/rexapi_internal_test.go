package rexapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// clientFunc is a Client from a function.
type clientFunc func(ctx context.Context, method string, args, result any) error

func (f clientFunc) Call(ctx context.Context, method string, args, result any) error {
	return f(ctx, method, args, result)
}

// TestTimeout reports Rex that doesn't answer in time as a timeout, by the
// caller's deadline or rex.*'s own.
func TestTimeout(t *testing.T) {
	var blockCalls atomic.Int32
	slow := clientFunc(func(ctx context.Context, method string, args, result any) error {
		switch method {
		case rex.MethodServerVersion, rex.MethodServerStatus:
			return nil
		case rex.MethodSessionList:
			return json.Unmarshal([]byte(`{"sessions":[{"session_id":"session:a"}]}`), result)
		case rex.MethodSessionView:
			// One window of 40 terminals.
			var blocks []string
			for i := range 40 {
				blocks = append(blocks, fmt.Sprintf(`{"block_id":"block:%d","creator_name":%q}`, i, rex.TerminalCreator))
			}
			return json.Unmarshal([]byte(`{"session_id":"session:a","windows":[{"layers":[{"blocks":[`+strings.Join(blocks, ",")+`]}]}]}`), result)
		}
		blockCalls.Add(1)
		<-ctx.Done()
		return fmt.Errorf("rex api call %s: %w", method, ctx.Err())
	})

	// rex.status's own deadline.
	s := newSvc(context.Background(), slow)
	s.readTimeout = 20 * time.Millisecond
	if _, err := s.status(context.Background(), struct{}{}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("rex.status past its deadline = %v, want a timeout", err)
	}
	// It stopped starting block reads once the deadline passed.
	if n := blockCalls.Load(); n > fanOut {
		t.Errorf("started %d block reads, want at most %d", n, fanOut)
	}

	// The caller's sooner deadline.
	s = newSvc(context.Background(), slow)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.status(ctx, struct{}{}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("rex.status past the caller's deadline = %v, want a timeout", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.focus(ctx, FocusParams{Session: "session:a", Block: "block:b"}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("rex.focus past its deadline = %v, want a timeout", err)
	}
}

func TestAgentOf(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 12, 3, 9, m, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name    string
		records []rex.StatusRecord
		want    Record
	}{
		{"newest among equals", []rex.StatusRecord{{ID: "a", State: "working", UpdatedAt: at(1)}, {ID: "b", State: "working", UpdatedAt: at(2)}}, Record{ID: "b", State: "working", UpdatedAt: at(2)}},
		{"error over working", []rex.StatusRecord{{State: "working", UpdatedAt: at(5)}, {ID: "x", State: "error", UpdatedAt: at(1)}}, Record{ID: "x", State: "error", UpdatedAt: at(1)}},
		{"unknown state is idle, unknown kind dropped", []rex.StatusRecord{{State: "sleeping", Kind: "nap", App: "x", UpdatedAt: at(1)}}, Record{State: "idle", App: "x", UpdatedAt: at(1)}},
		{"effective app wins", []rex.StatusRecord{{State: "blocked", Kind: "auth", App: "a", EffectiveApp: "b", UpdatedAt: at(1)}}, Record{State: "blocked", Kind: "auth", App: "b", UpdatedAt: at(1)}},
	} {
		got := agentOf(tc.records)
		if got == nil || got.Record != tc.want {
			t.Errorf("%s: agentOf = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if agentOf(nil) != nil {
		t.Error("agentOf(nil) isn't nil")
	}
}

func TestCwdOf(t *testing.T) {
	for in, want := range map[string]string{
		"file://ws1/home/me/a%20b": "/home/me/a b",
		"file:///tmp":              "/tmp",
		"/home/me":                 "/home/me",
		"":                         "",
	} {
		if got := cwdOf(in); got != want {
			t.Errorf("cwdOf(%q) = %q, want %q", in, got, want)
		}
	}
}
