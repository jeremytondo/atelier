// Package t3 reads T3 Code, the agent and worktree UI, from its server on
// this machine, over the server's own read-only interfaces:
//
//   - $T3CODE_HOME/userdata/server-runtime.json, which the running server
//     writes, says where it listens, its pid and version;
//   - GET /.well-known/t3/environment, unauthenticated, describes the
//     environment: its ID, label, platform and server version;
//   - POST /mcp is T3's MCP endpoint (Streamable HTTP, JSON-RPC), whose
//     t3_project_list and t3_thread_list tools list projects and threads.
//     It needs a bearer token for an MCP client session; a read-only one,
//     with only the orchestration:read scope, is enough. Atelier never
//     mints one: the user issues it with `t3 auth session issue` and saves
//     it in a file only they can read.
//
// Nothing here starts, changes or messages anything in T3 Code.
package t3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// protocolVersion is the MCP revision Atelier speaks, T3's own CLI's.
	protocolVersion = "2025-06-18"
	// maxBody bounds what Atelier reads of any one response.
	maxBody = 16 << 20
	// maxRuntimeFile and maxTokenFile bound the files Atelier reads.
	maxRuntimeFile = 64 << 10
	maxTokenFile   = 4 << 10
	// closeTimeout bounds ending an MCP session once its call is done,
	// within the caller's deadline.
	closeTimeout = 2 * time.Second
)

var (
	// ErrNotInstalled is returned when there's no T3 Code data directory.
	ErrNotInstalled = errors.New("T3 Code isn't installed")
	// ErrNotRunning is returned when no T3 Code server is running.
	ErrNotRunning = errors.New("no T3 Code server is running")
	// ErrNoToken is returned when there's no token for T3's MCP endpoint.
	ErrNoToken = errors.New("no T3 Code token")
	// ErrTokenUnsafe is returned when the token file could be read by
	// others, or isn't a regular file.
	ErrTokenUnsafe = errors.New("the T3 Code token file isn't private")
	// ErrUnauthorized is returned when T3 refuses the token.
	ErrUnauthorized = errors.New("T3 Code refused the token")
)

// ToolError is a tool's own failure, such as a project it doesn't know.
type ToolError struct {
	Tool    string
	Message string
}

func (e *ToolError) Error() string { return fmt.Sprintf("t3 %s: %s", e.Tool, e.Message) }

// RPCError is a JSON-RPC error T3's MCP endpoint returned.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("t3 mcp: %s (%d)", e.Message, e.Code) }

// Home is T3 Code's data directory: $T3CODE_HOME when it's an absolute
// path, else .t3 in home when that is, else "", which a Client reads as
// T3 not installed.
func Home(home string) string {
	if env := os.Getenv("T3CODE_HOME"); filepath.IsAbs(env) {
		return env
	}
	if !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".t3")
}

// Client reads a T3 Code server over HTTP. It's safe for concurrent use.
type Client struct {
	// Home is T3 Code's data directory, holding userdata/server-runtime.json.
	Home string
	// TokenFile holds the bearer token for T3's MCP endpoint. It's read
	// for every session, so a token saved while the server runs is used.
	TokenFile string
	// HTTP defaults to a client that never uses a proxy or follows a
	// redirect, so the token goes only to T3's own origin.
	HTTP *http.Client
	// Owned checks, before the token is sent, that the server at origin,
	// whose runtime file names pid, is the user's own, failing with
	// ErrNotOwned when it isn't. It defaults to checking that pid runs as
	// this user and, on Linux, that what listens on origin's port does;
	// tests replace it.
	Owned func(pid int, origin *url.URL) error
}

var defaultHTTP = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

// runtime reads server-runtime.json, failing with ErrNotInstalled without
// T3's data directory and ErrNotRunning without the file.
func (c *Client) runtime() (Runtime, *url.URL, error) {
	var rt Runtime
	if c.Home == "" {
		return rt, nil, ErrNotInstalled
	}
	if info, err := os.Stat(c.Home); err != nil || !info.IsDir() {
		return rt, nil, ErrNotInstalled
	}
	data, err := readSmall(filepath.Join(c.Home, "userdata", "server-runtime.json"), maxRuntimeFile)
	if errors.Is(err, fs.ErrNotExist) {
		return rt, nil, ErrNotRunning
	}
	if err != nil {
		return rt, nil, err
	}
	if err := json.Unmarshal(data, &rt); err != nil {
		return rt, nil, fmt.Errorf("reading T3 Code's server-runtime.json: %w", err)
	}
	origin, err := parseOrigin(rt.Origin)
	if err != nil {
		return rt, nil, fmt.Errorf("T3 Code's server-runtime.json has no usable origin: %w", err)
	}
	return rt, origin, nil
}

// parseOrigin parses T3's origin: a bare http or https origin, with no
// user, path, query or fragment, on a literal loopback address, in
// 127.0.0.0/8 or ::1, never a name such as localhost, which could resolve
// elsewhere. T3 publishes its local server as one, such as
// http://127.0.0.1:3773; it reaches other devices only through Tailscale
// Serve, which Atelier never uses, so the token never leaves this machine.
func parseOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, err
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("%q isn't http or https", raw)
	case u.Opaque != "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "":
		return nil, fmt.Errorf("%q isn't a bare origin", raw)
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || ip.Zone() != "" || !(ip.Is4() && ip.IsLoopback() || ip == netip.IPv6Loopback()) {
		return nil, fmt.Errorf("%q isn't on a loopback address, such as 127.0.0.1 or [::1]", raw)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// Environment reads where the running server listens and describes its
// environment. It fails with ErrNotInstalled, ErrNotRunning, or ctx's
// error when ctx ends first.
func (c *Client) Environment(ctx context.Context) (Runtime, Environment, error) {
	rt, env, _, err := c.environment(ctx)
	return rt, env, err
}

// environment is Environment, also giving the origin that just answered
// with T3's descriptor: the only one Open sends the token to.
func (c *Client) environment(ctx context.Context) (Runtime, Environment, *url.URL, error) {
	var env Environment
	rt, origin, err := c.runtime()
	if err != nil {
		return rt, env, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.JoinPath("/.well-known/t3/environment").String(), nil)
	if err != nil {
		return rt, env, nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http().Do(req)
	if err != nil {
		return rt, env, nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rt, env, nil, fmt.Errorf("T3 Code's environment descriptor: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return rt, env, nil, transportError(ctx, err)
	}
	if err := json.Unmarshal(body, &env); err != nil || env.EnvironmentID == "" {
		return rt, env, nil, fmt.Errorf("T3 Code's environment descriptor isn't one: %s", firstLine(body))
	}
	return rt, env, origin, nil
}

// transportError is err, as ctx's error once ctx has ended, or
// ErrNotRunning when nothing listens.
func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("t3: %w", ctx.Err())
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return ErrNotRunning
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	return err
}

// token reads the bearer token: the file's first line, which must be the
// only one, in a regular file only its owner can read. It checks the file
// it opened, never following a symlink, so the file can't be swapped
// between the check and the read. O_NONBLOCK keeps a FIFO from blocking
// the open; it's refused as not a regular file.
func (c *Client) token() (string, error) {
	if c.TokenFile == "" {
		return "", ErrNoToken
	}
	f, err := os.OpenFile(c.TokenFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("%w: %s doesn't exist", ErrNoToken, c.TokenFile)
	case errors.Is(err, syscall.ELOOP):
		return "", fmt.Errorf("%w: %s is a symlink", ErrTokenUnsafe, c.TokenFile)
	case err != nil:
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s isn't a regular file", ErrTokenUnsafe, c.TokenFile)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%w: %s can be read by others; chmod 600 it", ErrTokenUnsafe, c.TokenFile)
	}
	data, err := readLimited(f, c.TokenFile, maxTokenFile)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrNoToken, c.TokenFile)
	}
	for _, r := range token {
		if r <= ' ' || r > '~' {
			return "", fmt.Errorf("%w: %s holds more than one token", ErrNoToken, c.TokenFile)
		}
	}
	return token, nil
}

// Session is an MCP session with T3's endpoint. Its calls may run
// concurrently. Close ends it.
type Session struct {
	c        *Client
	endpoint string
	token    string

	id       string // mcp-session-id, once T3 gave one
	protocol string // the MCP revision T3 answered initialize with
	next     atomic.Int64
}

// Open starts an MCP session with the running server, once its origin
// has answered with T3's environment descriptor, and the server checks out
// as the user's own (see Owned), so the token never goes to something else
// listening where a stale server-runtime.json points. It fails with
// ErrNotInstalled, ErrNotRunning, ErrNotOwned, ErrNoToken, ErrTokenUnsafe,
// ErrUnauthorized, an *RPCError, or ctx's error.
func (c *Client) Open(ctx context.Context) (*Session, error) {
	rt, _, origin, err := c.environment(ctx)
	if err != nil {
		return nil, err
	}
	owned := c.Owned
	if owned == nil {
		owned = ownedServer
	}
	if err := owned(rt.PID, origin); err != nil {
		return nil, err
	}
	token, err := c.token()
	if err != nil {
		return nil, err
	}
	s := &Session{c: c, endpoint: origin.JoinPath("/mcp").String(), token: token}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	err = s.request(ctx, true, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "atelier", "version": "0"},
	}, &init)
	if err != nil {
		s.Close(ctx)
		return nil, err
	}
	s.protocol = init.ProtocolVersion
	if err := s.notify(ctx, "notifications/initialized"); err != nil {
		s.Close(ctx)
		return nil, err
	}
	return s, nil
}

// Call calls a tool with args and decodes its structured result into
// result. A tool's own failure is a *ToolError.
func (s *Session) Call(ctx context.Context, tool string, args, result any) error {
	var res struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := s.request(ctx, false, "tools/call", map[string]any{"name": tool, "arguments": args}, &res); err != nil {
		return err
	}
	if res.IsError {
		msg := "the tool failed"
		for _, c := range res.Content {
			if c.Text == "" {
				continue
			}
			msg = c.Text
			var failure struct{ Message string }
			if json.Unmarshal([]byte(c.Text), &failure) == nil && failure.Message != "" {
				msg = failure.Message
			}
			break
		}
		return &ToolError{Tool: tool, Message: msg}
	}
	if sc := bytes.TrimSpace(res.StructuredContent); len(sc) == 0 || bytes.Equal(sc, []byte("null")) {
		return fmt.Errorf("t3 %s returned no structured result", tool)
	}
	if err := json.Unmarshal(res.StructuredContent, result); err != nil {
		return fmt.Errorf("reading t3 %s: %w", tool, err)
	}
	return nil
}

// Close ends the session, so T3 drops it at once. It gives up at once
// when ctx is done, and otherwise by ctx's deadline or after closeTimeout,
// whichever is sooner, even if ctx is canceled meanwhile.
func (s *Session) Close(ctx context.Context) {
	if s.id == "" || ctx.Err() != nil {
		return
	}
	deadline := time.Now().Add(closeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.endpoint, nil)
	if err != nil {
		return
	}
	s.headers(req)
	if resp, err := s.c.http().Do(req); err == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
	}
}

func (s *Session) headers(req *http.Request) {
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+s.token)
	if s.id != "" {
		req.Header.Set("Mcp-Session-Id", s.id)
	}
	if s.protocol != "" {
		req.Header.Set("Mcp-Protocol-Version", s.protocol)
	}
}

// post sends one JSON-RPC message and returns the response, once its
// status says it was accepted. Opening, it keeps the session's ID.
func (s *Session) post(ctx context.Context, opening bool, msg any) (*http.Response, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	s.headers(req)
	resp, err := s.c.http().Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	if opening {
		s.id = resp.Header.Get("Mcp-Session-Id")
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		resp.Body.Close()
		return nil, ErrUnauthorized
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("T3 Code's MCP endpoint: HTTP %d: %s", resp.StatusCode, firstLine(data))
	}
	return resp, nil
}

func (s *Session) notify(ctx context.Context, method string) error {
	resp, err := s.post(ctx, false, map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	return nil
}

// envelope is a JSON-RPC message.
type envelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

// request sends a JSON-RPC request and decodes its result into result.
// The answer comes as JSON, or as a server-sent event stream that may
// carry other messages first.
func (s *Session) request(ctx context.Context, opening bool, method string, params, result any) error {
	id := s.next.Add(1)
	resp, err := s.post(ctx, opening, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	want := fmt.Sprint(id)
	var found *envelope
	check := func(data []byte) {
		var msgs []envelope
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
			_ = json.Unmarshal(data, &msgs)
		} else {
			var m envelope
			if json.Unmarshal(data, &m) == nil {
				msgs = []envelope{m}
			}
		}
		for i := range msgs {
			if msgs[i].Method == "" && string(msgs[i].ID) == want {
				found = &msgs[i]
			}
		}
	}
	body := io.LimitReader(resp.Body, maxBody)
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media == "text/event-stream" {
		err = readEvents(body, func(data []byte) bool {
			check(data)
			return found == nil
		})
	} else {
		var data []byte
		if data, err = io.ReadAll(body); err == nil {
			check(data)
		}
	}
	if err != nil {
		return transportError(ctx, err)
	}
	if found == nil {
		return fmt.Errorf("T3 Code's MCP endpoint didn't answer %s", method)
	}
	if found.Error != nil {
		return found.Error
	}
	if err := json.Unmarshal(found.Result, result); err != nil {
		return fmt.Errorf("reading T3 Code's answer to %s: %w", method, err)
	}
	return nil
}

// readEvents passes each server-sent event's data to f, until f returns
// false or the stream ends.
func readEvents(r io.Reader, f func(data []byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxBody)
	var data bytes.Buffer
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if data.Len() > 0 && !f(data.Bytes()) {
				return nil
			}
			data.Reset()
			continue
		}
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimPrefix(rest, []byte(" ")))
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if data.Len() > 0 {
		f(data.Bytes())
	}
	return nil
}

// readSmall reads a file of at most limit bytes.
func readSmall(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, path, limit)
}

// readLimited reads r, path's contents, of at most limit bytes.
func readLimited(r io.Reader, path string, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return data, nil
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}
