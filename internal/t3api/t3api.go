// Package t3api serves t3.*: T3 Code, the agent and worktree UI, as its
// server on this machine reports it. t3.status gives the server's version,
// where it listens and how many projects and threads it has; t3.projects
// lists its projects; t3.threads its threads, without their messages. T3
// Code stays the UI for agents and worktrees: Atelier only looks.
//
// The t3 capability is live while T3's server answers its unauthenticated
// environment descriptor. Projects and threads come from T3's MCP endpoint,
// with a read-only token the user issues and saves for Atelier.
package t3api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/fanout"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/probe"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const (
	// capability is t3.*'s capability, live while T3's server answers.
	capability = "t3"
	// probeTTL is how long the server trusts its last check of T3.
	probeTTL = 15 * time.Second
	// probeTimeout bounds that check.
	probeTimeout = 3 * time.Second
	// readTimeout bounds each t3.* call, unless the caller's deadline is
	// sooner.
	readTimeout = 15 * time.Second
	// fanOut bounds the tool calls in flight in one call.
	fanOut = 8
	// maxPages bounds paging through projects or threads.
	maxPages = 20
	// maxThreads is the most t3.threads returns.
	maxThreads = 500
	// defaultThreads is how many t3.threads returns without a limit.
	defaultThreads = 100
	// tokenFileName is the token's file, next to the host_id.
	tokenFileName = "t3-token"
	// issueHint says how to give Atelier a token.
	issueHint = "issue a read-only one with `t3 auth session issue --scope orchestration:read --subject mcp-client --label atelier --ttl 90d --token-only` and save it there, readable only by you. " +
		"Keep --scope orchestration:read: without it, T3 grants its broad default scopes, including operate and write. A TTL of 30 to 90 days is a good balance"
)

// Client reads T3 Code. Its real one runs over T3's local HTTP server.
type Client interface {
	// Environment reports where the running server listens and its
	// environment, failing with t3.ErrNotInstalled, t3.ErrNotRunning or
	// ctx's error.
	Environment(ctx context.Context) (t3.Runtime, t3.Environment, error)
	// Open starts a session with T3's MCP endpoint, failing also with
	// t3.ErrNoToken, t3.ErrTokenUnsafe or t3.ErrUnauthorized.
	Open(ctx context.Context) (Session, error)
}

// Session calls T3's MCP tools. Its calls may run concurrently.
type Session interface {
	// Call calls a tool and decodes its result into result, failing with
	// a *t3.ToolError for the tool's own failure.
	Call(ctx context.Context, tool string, args, result any) error
	// Close ends the session, within ctx's deadline.
	Close(ctx context.Context)
}

// Config configures t3.*.
type Config struct {
	// Client reads T3. It defaults to T3's server found through
	// $T3CODE_HOME (~/.t3) with the token in TokenFile; tests replace it,
	// so they never touch the user's T3.
	Client Client
	// TokenFile holds the token for T3's MCP endpoint. It defaults to
	// t3-token next to the host_id.
	TokenFile string
}

// httpClient is the real Client.
type httpClient struct{ c *t3.Client }

func (h httpClient) Environment(ctx context.Context) (t3.Runtime, t3.Environment, error) {
	return h.c.Environment(ctx)
}

func (h httpClient) Open(ctx context.Context) (Session, error) {
	s, err := h.c.Open(ctx)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Status is t3.status's result.
type Status struct {
	Version        string        `json:"version" doc:"The T3 Code server's version."`
	EnvironmentID  string        `json:"environment_id" doc:"T3's ID for this environment, as its thread links carry."`
	Label          string        `json:"label,omitempty" doc:"The environment's label in T3."`
	Platform       string        `json:"platform,omitempty" doc:"Such as linux_x64 or darwin_arm64."`
	URL            string        `json:"url" doc:"Where the server listens on this machine. Other devices reach it through Tailscale Serve on :443 when set up."`
	PID            int           `json:"pid,omitempty"`
	StartedAt      time.Time     `json:"started_at,omitzero"`
	ServiceManaged bool          `json:"service_managed" doc:"Whether it runs as T3's background service (t3code.service)."`
	Listing        string        `json:"listing" doc:"ok when projects and threads can be read; else no_token, token_unsafe or token_refused, and projects and threads are absent."`
	ListingError   string        `json:"listing_error,omitempty" doc:"Why they can't, and how to fix it."`
	Projects       *int          `json:"projects,omitempty"`
	Threads        *ThreadCounts `json:"threads,omitempty"`
}

// ThreadCounts counts threads.
type ThreadCounts struct {
	Total  int `json:"total"`
	Active int `json:"active" doc:"Preparing, queued, starting, running or waiting."`
}

// Project is a T3 project.
type Project struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Path          string    `json:"path" doc:"Its workspace root on this machine."`
	Archived      bool      `json:"archived,omitempty"`
	Threads       int       `json:"threads"`
	ActiveThreads int       `json:"active_threads"`
	UpdatedAt     time.Time `json:"updated_at,omitzero"`
}

// Projects is t3.projects's result.
type Projects struct {
	Projects []Project `json:"projects" doc:"In T3's order."`
}

// ThreadsParams are t3.threads's params.
type ThreadsParams struct {
	Project    string `json:"project,omitempty" doc:"Only this project's threads: its ID, or its path, from t3.projects. Every project's when absent."`
	ActiveOnly bool   `json:"active_only,omitempty" doc:"Only threads at work or waiting: preparing, queued, starting, running or waiting."`
	Limit      *int   `json:"limit,omitempty" doc:"The most to return, from 1 to 500; 100 when absent."`
}

// Thread is a T3 thread, without its messages.
type Thread struct {
	ID               string    `json:"id"`
	Title            string    `json:"title"`
	ProjectID        string    `json:"project_id"`
	Project          string    `json:"project,omitempty" doc:"The project's name."`
	Status           string    `json:"status" doc:"idle, or its latest run's: preparing, queued, starting, running, waiting, completed, interrupted, failed, cancelled or rolled_back."`
	Active           bool      `json:"active" doc:"Whether its status is preparing, queued, starting, running or waiting."`
	Settled          bool      `json:"settled,omitempty" doc:"Whether it's settled: done with, and out of T3's sidebar."`
	Snoozed          bool      `json:"snoozed,omitempty"`
	ParentID         string    `json:"parent_id,omitempty" doc:"The thread it was forked from or delegated by."`
	Subagent         bool      `json:"subagent,omitempty" doc:"Whether it's a subagent of parent_id."`
	Provider         string    `json:"provider,omitempty" doc:"The provider instance running it, such as claudeAgent or codex."`
	Model            string    `json:"model,omitempty"`
	OpenPullRequests int       `json:"open_pull_requests,omitempty"`
	Link             string    `json:"link,omitempty" doc:"A t3-thread:// link that opens it in T3 Code."`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Threads is t3.threads's result.
type Threads struct {
	Threads   []Thread `json:"threads" doc:"Newest first."`
	Total     int      `json:"total" doc:"How many match, returned or not."`
	Truncated bool     `json:"truncated,omitempty" doc:"Whether more match than were returned."`
}

// svc serves t3.*.
type svc struct {
	client      Client
	tokenFile   string
	probe       *probe.Cached
	readTimeout time.Duration
}

// Register adds t3.*, all needing its capability, t3, to srv, with t3 live
// while T3 Code's server answers.
func Register(srv *server.Server, cfg Config) {
	if cfg.TokenFile == "" {
		if id, err := host.DefaultIDPath(); err == nil {
			cfg.TokenFile = filepath.Join(filepath.Dir(id), tokenFileName)
		}
	}
	if cfg.Client == nil {
		home, _ := os.UserHomeDir()
		cfg.Client = httpClient{&t3.Client{Home: t3.Home(home), TokenFile: cfg.TokenFile}}
	}
	s := newSvc(srv.Context(), cfg.Client, cfg.TokenFile)
	srv.AddCapability(capability, func(context.Context) bool { return s.probe.Live() })
	s.register(srv.Registry())
}

func newSvc(life context.Context, client Client, tokenFile string) *svc {
	s := &svc{client: client, tokenFile: tokenFile, readTimeout: readTimeout}
	// T3 missing or stopped is an answer, not an error, so nothing is
	// logged.
	s.probe = &probe.Cached{TTL: probeTTL, Timeout: probeTimeout, Life: life, Check: func(ctx context.Context) bool {
		_, _, err := client.Environment(ctx)
		return err == nil
	}}
	return s
}

func (s *svc) register(reg *rpc.Registry) {
	created := time.Date(2026, 12, 2, 16, 20, 0, 0, time.UTC)
	updated := time.Date(2026, 12, 3, 9, 41, 7, 0, time.UTC)
	projects, threads := 2, ThreadCounts{Total: 14, Active: 2}
	thread := Thread{
		ID: "6f1c2a4e-8d3b-4f7a-9c21-0b5e7d9a3f10", Title: "Add a dark theme", ProjectID: "0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3", Project: "webapp",
		Status: "running", Active: true, Provider: "claudeAgent", Model: "claude-opus-5-5",
		Link:      "t3-thread://v2/2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a/6f1c2a4e-8d3b-4f7a-9c21-0b5e7d9a3f10",
		CreatedAt: created, UpdatedAt: updated,
	}

	rpc.Register(reg, rpc.Spec{
		Name:    "t3.status",
		Summary: "Report the T3 Code server's version, where it listens, and how many projects and threads it has.",
		Description: "Reads T3's server-runtime.json and its environment descriptor, then counts projects and threads through T3's MCP endpoint within 15 seconds. " +
			"Without a usable token, it reports the server without counts, and listing says why.",
		Examples: []rpc.Example{
			{Title: "T3 Code running, with a token", Params: struct{}{}, Result: Status{
				Version: "0.1.14", EnvironmentID: "2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a", Label: "ws1", Platform: "linux_x64",
				URL: "http://127.0.0.1:3773", PID: 4242, StartedAt: created, ServiceManaged: true,
				Listing: "ok", Projects: &projects, Threads: &threads,
			}},
			{Title: "T3 Code running, without a token", Params: struct{}{}, Result: Status{
				Version: "0.1.14", EnvironmentID: "2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a", Label: "ws1", Platform: "linux_x64",
				URL: "http://127.0.0.1:3773", PID: 4242, StartedAt: created, ServiceManaged: true,
				Listing: "no_token", ListingError: "no T3 Code token: ~/.local/state/atelier/t3-token doesn't exist; " + issueHint,
			}},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, s.status)

	rpc.Register(reg, rpc.Spec{
		Name:        "t3.projects",
		Summary:     "List T3 Code's projects, with their paths and how many threads each has, and how many are active.",
		Description: "Reads T3's MCP tools t3_project_list and t3_thread_list, within 15 seconds. Deleted projects are left out.",
		Notes: []string{
			"It needs Atelier's read-only T3 token; without one it fails with refused, saying how to issue one.",
		},
		Examples: []rpc.Example{{Title: "Two projects", Params: struct{}{}, Result: Projects{Projects: []Project{
			{ID: "0b6c1d2e-3f40-4a5b-8c6d-7e8f90a1b2c3", Name: "webapp", Path: "/home/me/Projects/webapp", Threads: 9, ActiveThreads: 2, UpdatedAt: updated},
			{ID: "5a4b3c2d-1e0f-4a9b-8c7d-6e5f4a3b2c1d", Name: "dotfiles", Path: "/home/me/dotfiles", Archived: true, Threads: 5, UpdatedAt: created},
		}}}},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, s.projects)

	limit := 20
	rpc.Register(reg, rpc.Spec{
		Name:        "t3.threads",
		Summary:     "List T3 Code's threads, newest first: title, project, status, model and a link to open each in T3. Never their messages.",
		Description: "Reads T3's MCP tool t3_thread_list, in every project or one, within 15 seconds. A subagent's thread, when T3 lists one, says so.",
		Notes: []string{
			"It needs Atelier's read-only T3 token; without one it fails with refused, saying how to issue one.",
			"A project T3 doesn't have fails with not_found on project.",
			"T3 Code stays the UI for threads: open link to read or answer one.",
		},
		Examples: []rpc.Example{
			{Title: "Active threads", Params: ThreadsParams{ActiveOnly: true, Limit: &limit}, Result: Threads{Threads: []Thread{thread}, Total: 1}},
			{Title: "One project's threads", Params: ThreadsParams{Project: "/home/me/Projects/webapp"}, Result: Threads{Threads: []Thread{thread}, Total: 1}},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, s.threads)
}

// status is t3.status.
func (s *svc) status(ctx context.Context, _ struct{}) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout)
	defer cancel()
	rt, env, err := s.client.Environment(ctx)
	if err != nil {
		return Status{}, s.rpcError(err)
	}
	res := Status{
		Version: env.ServerVersion, EnvironmentID: env.EnvironmentID, Label: env.Label,
		URL: rt.Origin, PID: rt.PID, StartedAt: rt.StartedAt, ServiceManaged: rt.ServiceManaged,
		Listing: "ok",
	}
	if res.Version == "" {
		res.Version = rt.ServerVersion
	}
	if env.Platform.OS != "" {
		res.Platform = env.Platform.OS
		if env.Platform.Arch != "" {
			res.Platform += "_" + env.Platform.Arch
		}
	}

	projects, threads, err := s.count(ctx)
	if listing := listingOf(err); listing != "" {
		res.Listing, res.ListingError = listing, s.tokenMessage(err)
		return res, nil
	}
	if err != nil {
		return Status{}, s.rpcError(err)
	}
	res.Projects, res.Threads = &projects, &threads
	return res, nil
}

// count counts T3's projects and threads.
func (s *svc) count(ctx context.Context) (int, ThreadCounts, error) {
	sess, err := s.client.Open(ctx)
	if err != nil {
		return 0, ThreadCounts{}, err
	}
	defer sess.Close(ctx)
	projects, err := listProjects(ctx, sess)
	if err != nil {
		return 0, ThreadCounts{}, err
	}
	counts, err := countThreads(ctx, sess, t3.ThreadListArgs{AllProjects: true})
	if err != nil {
		return 0, ThreadCounts{}, err
	}
	return len(projects), counts, nil
}

// projects is t3.projects.
func (s *svc) projects(ctx context.Context, _ struct{}) (Projects, error) {
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout)
	defer cancel()
	sess, err := s.client.Open(ctx)
	if err != nil {
		return Projects{}, s.rpcError(err)
	}
	defer sess.Close(ctx)
	list, err := listProjects(ctx, sess)
	if err != nil {
		return Projects{}, s.rpcError(err)
	}
	out := make([]Project, len(list))
	err = fanout.Each(ctx, fanOut, len(list), func(ctx context.Context, i int) error {
		p := list[i]
		counts, err := countThreads(ctx, sess, t3.ThreadListArgs{ProjectID: p.ID})
		out[i] = Project{
			ID: p.ID, Name: p.Title, Path: p.WorkspaceRoot, Archived: p.ArchivedAt != nil,
			Threads: counts.Total, ActiveThreads: counts.Active, UpdatedAt: p.UpdatedAt,
		}
		return err
	})
	if err != nil {
		return Projects{}, s.rpcError(err)
	}
	return Projects{Projects: out}, nil
}

// threads is t3.threads.
func (s *svc) threads(ctx context.Context, p ThreadsParams) (Threads, error) {
	limit := defaultThreads
	if p.Limit != nil {
		limit = *p.Limit
	}
	if limit < 1 || limit > maxThreads {
		return Threads{}, rpc.Errorf(rpc.CodeBadRequest, "limit is %d; it must be from 1 to %d", limit, maxThreads).WithField("limit")
	}
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout)
	defer cancel()
	sess, err := s.client.Open(ctx)
	if err != nil {
		return Threads{}, s.rpcError(err)
	}
	defer sess.Close(ctx)
	projects, err := listProjects(ctx, sess)
	if err != nil {
		return Threads{}, s.rpcError(err)
	}
	names := make(map[string]string, len(projects))
	for _, pr := range projects {
		names[pr.ID] = pr.Title
	}

	args := t3.ThreadListArgs{AllProjects: true}
	if p.Project != "" {
		id, ok := findProject(projects, p.Project)
		if !ok {
			return Threads{}, rpc.Errorf(rpc.CodeNotFound, "T3 Code has no project %q; t3.projects lists them", p.Project).WithField("project")
		}
		args = t3.ThreadListArgs{ProjectID: id}
	}
	if p.ActiveOnly {
		args.Statuses = t3.ActiveStatuses
	}
	res := Threads{Threads: []Thread{}}
	more, pages := false, 0
	for cursor := 0; ; {
		args.Cursor, args.Limit = cursor, min(t3.MaxPage, limit-len(res.Threads))
		var page t3.ThreadList
		if err := sess.Call(ctx, t3.ToolThreadList, args, &page); err != nil {
			return Threads{}, s.rpcError(err)
		}
		res.Total = page.Total
		for _, th := range page.Threads {
			if len(res.Threads) < limit {
				res.Threads = append(res.Threads, threadOf(th, names))
			}
		}
		more = page.NextCursor != nil
		if pages++; !more || len(page.Threads) == 0 || *page.NextCursor <= cursor || len(res.Threads) >= limit || pages >= maxPages {
			break
		}
		cursor = *page.NextCursor
	}
	res.Truncated = more || res.Total > len(res.Threads)
	return res, nil
}

// listProjects pages through T3's projects, leaving out deleted ones.
func listProjects(ctx context.Context, sess Session) ([]t3.Project, error) {
	out := []t3.Project{}
	cursor := 0
	for range maxPages {
		var page t3.ProjectList
		if err := sess.Call(ctx, t3.ToolProjectList, t3.ProjectListArgs{Cursor: cursor, Limit: t3.MaxPage}, &page); err != nil {
			return nil, err
		}
		for _, p := range page.Projects {
			if p.DeletedAt == nil {
				out = append(out, p)
			}
		}
		if page.NextCursor == nil || *page.NextCursor <= cursor {
			break
		}
		cursor = *page.NextCursor
	}
	return out, nil
}

// countThreads counts the threads args selects, and the active ones among
// them, from T3's totals.
func countThreads(ctx context.Context, sess Session, args t3.ThreadListArgs) (ThreadCounts, error) {
	var all, active t3.ThreadList
	args.Limit = 1
	if err := sess.Call(ctx, t3.ToolThreadList, args, &all); err != nil {
		return ThreadCounts{}, err
	}
	args.Statuses = t3.ActiveStatuses
	if err := sess.Call(ctx, t3.ToolThreadList, args, &active); err != nil {
		return ThreadCounts{}, err
	}
	return ThreadCounts{Total: all.Total, Active: active.Total}, nil
}

// findProject finds a project by its ID, or by its workspace root.
func findProject(projects []t3.Project, ref string) (string, bool) {
	for _, p := range projects {
		if p.ID == ref {
			return p.ID, true
		}
	}
	if filepath.IsAbs(ref) {
		ref = filepath.Clean(ref)
		for _, p := range projects {
			if filepath.Clean(p.WorkspaceRoot) == ref {
				return p.ID, true
			}
		}
	}
	return "", false
}

func threadOf(th t3.Thread, names map[string]string) Thread {
	out := Thread{
		ID: th.ThreadID, Title: th.Title, ProjectID: th.ProjectID, Project: names[th.ProjectID],
		Status: th.Status, Active: slices.Contains(t3.ActiveStatuses, th.Status), Settled: th.Settled, Snoozed: th.Snoozed,
		Provider: th.ProviderInstanceID, Model: th.Model, OpenPullRequests: th.OpenPullRequestCount,
		Link: linkOf(th.Link), CreatedAt: th.CreatedAt, UpdatedAt: th.UpdatedAt,
	}
	if th.ParentThreadID != nil {
		out.ParentID = *th.ParentThreadID
	}
	out.Subagent = th.RelationshipToParent != nil && *th.RelationshipToParent == "subagent"
	return out
}

// linkOf is the URL in T3's thread link, a Markdown link such as
// [title](t3-thread://v2/<environment>/<thread>), or "" without one.
func linkOf(link string) string {
	if i := strings.LastIndex(link, "]("); i >= 0 && strings.HasSuffix(link, ")") {
		link = link[i+2 : len(link)-1]
	}
	if !strings.HasPrefix(link, "t3-thread://") && !strings.HasPrefix(link, "https://") && !strings.HasPrefix(link, "http://") {
		return ""
	}
	return link
}

// listingOf names why projects and threads can't be read for want of a
// usable token, or is "".
func listingOf(err error) string {
	switch {
	case errors.Is(err, t3.ErrNoToken):
		return "no_token"
	case errors.Is(err, t3.ErrTokenUnsafe):
		return "token_unsafe"
	case errors.Is(err, t3.ErrUnauthorized):
		return "token_refused"
	}
	return ""
}

// tokenMessage says what's wrong with the token, and how to fix it.
func (s *svc) tokenMessage(err error) string {
	where := s.tokenFile
	if where == "" {
		where = "Atelier's t3-token file"
	}
	if errors.Is(err, t3.ErrUnauthorized) {
		return "T3 Code refused the token in " + where + ", which may have expired or been revoked; " + issueHint
	}
	if errors.Is(err, t3.ErrTokenUnsafe) {
		return err.Error()
	}
	return err.Error() + "; " + issueHint
}

// rpcError is a failed read of T3 as an API error. T3 gone is
// unavailable, and drops the capability at once; a token problem is
// refused; ctx's end is left as is, so a deadline is a timeout.
func (s *svc) rpcError(err error) error {
	var terr *t3.ToolError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, t3.ErrNotRunning):
		s.probe.Reset()
		return rpc.NewError(rpc.CodeUnavailable, "T3 Code isn't running")
	case errors.Is(err, t3.ErrNotInstalled):
		s.probe.Reset()
		return rpc.NewError(rpc.CodeUnavailable, "T3 Code isn't installed")
	case listingOf(err) != "":
		return rpc.NewError(rpc.CodeRefused, s.tokenMessage(err))
	case errors.As(err, &terr):
		return rpc.Errorf(rpc.CodeUnavailable, "T3 Code's %s failed: %s", terr.Tool, terr.Message)
	}
	return rpc.Errorf(rpc.CodeUnavailable, "%v", err)
}
