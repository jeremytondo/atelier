package t3api

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// slowT3 answers the environment and its project list, and never a thread
// list: each waits for ctx to end.
type slowT3 struct{}

func (slowT3) Environment(context.Context) (t3.Runtime, t3.Environment, error) {
	return t3.Runtime{}, t3.Environment{EnvironmentID: "e"}, nil
}

func (slowT3) Open(context.Context) (Session, error) { return slowSession{}, nil }

type slowSession struct{}

func (slowSession) Close(context.Context) {}

func (slowSession) Call(ctx context.Context, tool string, _, result any) error {
	if tool == t3.ToolProjectList {
		return json.Unmarshal([]byte(`{"projects":[{"id":"p1"},{"id":"p2"}],"nextCursor":null}`), result)
	}
	<-ctx.Done()
	return fmt.Errorf("t3: %w", ctx.Err())
}

// TestTimeout reports T3 that doesn't answer in time as a timeout, by the
// caller's deadline or t3.*'s own.
func TestTimeout(t *testing.T) {
	s := newSvc(context.Background(), slowT3{}, "")
	s.readTimeout = 20 * time.Millisecond
	ctx := context.Background()
	if _, err := s.status(ctx, struct{}{}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("t3.status past its deadline = %v, want a timeout", err)
	}
	if _, err := s.projects(ctx, struct{}{}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("t3.projects past its deadline = %v, want a timeout", err)
	}
	if _, err := s.threads(ctx, ThreadsParams{}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("t3.threads past its deadline = %v, want a timeout", err)
	}

	// The caller's sooner deadline.
	s = newSvc(context.Background(), slowT3{}, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.threads(ctx, ThreadsParams{}); rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Errorf("t3.threads past the caller's deadline = %v, want a timeout", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("t3.threads took %s to give up", d)
	}
}

func TestLinkOf(t *testing.T) {
	for in, want := range map[string]string{
		"[A title](t3-thread://v2/env/thread)":         "t3-thread://v2/env/thread",
		"[A [bracketed] title](t3-thread://v2/env/t1)": "t3-thread://v2/env/t1",
		"t3-thread://v2/env/t2":                        "t3-thread://v2/env/t2",
		"https://app.t3.codes/t/1":                     "https://app.t3.codes/t/1",
		"[x](javascript:alert(1))":                     "",
		"":                                             "",
	} {
		if got := linkOf(in); got != want {
			t.Errorf("linkOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// pagedT3 lists one project, and threads a page at a time: one thread a
// page, or none when empty, always with a next cursor.
type pagedT3 struct {
	empty bool
	arch  string
	calls int
}

func (p *pagedT3) Environment(context.Context) (t3.Runtime, t3.Environment, error) {
	var env t3.Environment
	env.EnvironmentID, env.Platform.OS, env.Platform.Arch = "e", "linux", p.arch
	return t3.Runtime{}, env, nil
}

func (p *pagedT3) Open(context.Context) (Session, error) { return p, nil }

func (p *pagedT3) Close(context.Context) {}

func (p *pagedT3) Call(_ context.Context, tool string, args, result any) error {
	if tool == t3.ToolProjectList {
		return json.Unmarshal([]byte(`{"projects":[{"id":"p1"}],"nextCursor":null}`), result)
	}
	p.calls++
	a := args.(t3.ThreadListArgs)
	next := a.Cursor + 1
	page := t3.ThreadList{Threads: []t3.Thread{{ThreadID: fmt.Sprint("t", a.Cursor)}}, NextCursor: &next, Total: 10000}
	if p.empty {
		page.Threads = nil
	}
	*result.(*t3.ThreadList) = page
	return nil
}

// TestThreadsPageCap stops paging through threads after maxPages pages,
// or at an empty page, even when T3 offers more.
func TestThreadsPageCap(t *testing.T) {
	p := &pagedT3{}
	limit := maxThreads
	res, err := newSvc(context.Background(), p, "").threads(context.Background(), ThreadsParams{Limit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	if p.calls != maxPages || len(res.Threads) != maxPages || !res.Truncated {
		t.Errorf("t3.threads made %d calls for %d threads (truncated %v), want %d", p.calls, len(res.Threads), res.Truncated, maxPages)
	}

	p = &pagedT3{empty: true}
	res, err = newSvc(context.Background(), p, "").threads(context.Background(), ThreadsParams{Limit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	if p.calls != 1 || len(res.Threads) != 0 || !res.Truncated {
		t.Errorf("t3.threads made %d calls for %d threads (truncated %v), want 1 call", p.calls, len(res.Threads), res.Truncated)
	}
}

// TestPlatform leaves the arch out of platform when T3 gives none.
func TestPlatform(t *testing.T) {
	for arch, want := range map[string]string{"x64": "linux_x64", "": "linux"} {
		res, err := newSvc(context.Background(), &pagedT3{arch: arch}, "").status(context.Background(), struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Platform != want {
			t.Errorf("platform with arch %q = %q, want %q", arch, res.Platform, want)
		}
	}
}
