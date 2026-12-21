// Package server is the Atelier daemon: one method registry served on two
// listeners that never share a trust boundary.
//
// server.sock, a Unix socket, is for local processes and admits only callers
// running as the server's own user, by their peer credentials. The tailnet
// listener, plain HTTP on TCP port 8443 at each of the machine's tailnet
// addresses, is for the owner's other machines: WireGuard encrypts the
// traffic and authenticates the machines, and the listener admits only
// connections `tailscale whois` says come from another machine of this
// machine's tailnet owner. Each listener checks its own admission, and
// neither trusts a request's headers, so nothing a caller sends can grant
// access, and a local process can't skip peer credentials by dialing this
// machine's own tailnet address.
//
// Both serve the same routes: POST /rpc, GET /ws, GET /api/help, GET
// /llms.txt and GET /healthz. Fleet servers also accept GET /transfer
// for the management side of a single transfer.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/socket"
)

// Keep the server status and the wire contract in sync.
const (
	APIRevision    = rpc.APIRevision
	APIMinRevision = rpc.APIMinRevision
)

// maxRequest bounds a request body or WebSocket message.
const maxRequest = 1 << 20

// shutdownTimeout bounds Run's shutdown. It exceeds twice job.Exec's SIGTERM
// grace period (job.execGrace), so a program that ignores SIGTERM is killed and
// its output drained, plus the WebSocket close wait.
const shutdownTimeout = 12 * time.Second

// Config configures a server.
type Config struct {
	FleetPolicyPath string
	// SocketPath is where server.sock listens; see socket.DefaultPath.
	SocketPath string
	// LocalOnly serves just the private socket, without a tailnet listener.
	LocalOnly bool
	// TailnetPort is the port the tailnet listener binds at each tailnet
	// address: socket.TailnetPort when it's empty, and a free one for each
	// address when it's "0".
	TailnetPort string
	// HostIDPath is where the host_id is kept; see host.DefaultIDPath.
	HostIDPath string
	// Probes read the machine for host.status, and Tailscale's state for
	// the tailnet listener's owner check.
	Probes host.Probes
	// TailnetAddrs reads the machine's tailnet addresses, for the tailnet
	// listener to bind. It fails with host.ErrOffTailnet when there are
	// none. Nil reads them with Probes.Tailscale.
	TailnetAddrs func(ctx context.Context) ([]netip.Addr, error)
	// WhoIs says which machine and user have a tailnet address, for the
	// tailnet listener's admission. Nil runs `tailscale whois`.
	WhoIs func(ctx context.Context, ip netip.Addr) (tailscale.WhoIs, error)
	// LoopbackPeers is for tests, whose tailnet listener and callers share
	// 127.0.0.1: a caller on a loopback address isn't refused as this
	// machine for sharing an address with the listener. The listener never
	// binds a loopback address on a real tailnet.
	LoopbackPeers bool
	// Logger defaults to discarding.
	Logger *slog.Logger
}

// Server is the Atelier daemon.
type Server struct {
	reg            *rpc.Registry
	host           *host.Host
	log            *slog.Logger
	uid            int
	instanceID     string
	pid            int
	startedAt      time.Time
	listeners      []Listener
	bus            *bus
	jobs           *job.Engine
	transferAccess func(context.Context, string, string, bool, bool) bool
	historyPath    string
	policyPath     string
	transferHome   string
	console        http.Handler

	tailnet      tailnetListener
	tailnetAddrs func(ctx context.Context) ([]netip.Addr, error)
	whois        func(ctx context.Context, ip netip.Addr) (tailscale.WhoIs, error)
	// identifying holds a slot for each tailnet connection being identified.
	identifying   chan struct{}
	loopbackPeers bool

	capMu sync.RWMutex
	caps  []capability

	// provMu guards providers, the namespaces providers registered, and
	// orders registering with unregistering. fwdSeq numbers forwarded calls.
	provMu     sync.Mutex
	providers  map[string]*provider
	provLimits providerLimits
	fwdSeq     atomic.Uint64

	// ctx is the server's lifetime: Shutdown cancels it as it begins, which
	// cancels the calls in flight over POST /rpc.
	ctx    context.Context
	cancel context.CancelFunc

	servers []*http.Server
	serving sync.WaitGroup // the Serve goroutines
	errc    chan error
	// closing is closed when Shutdown starts. mu orders it with ws.Add and
	// background.Add, so Shutdown's waits can't race a WebSocket connection
	// or background work starting.
	mu      sync.Mutex
	closing chan struct{}
	ws      sync.WaitGroup
	// started is set by Start, which starts the work Go queued in pending
	// before it. background counts the work running.
	started    bool
	pending    []func(ctx context.Context)
	background sync.WaitGroup
}

// New returns a server for cfg, reading or creating its host_id. It doesn't
// listen until Start.
func New(cfg Config) (*Server, error) {
	if cfg.SocketPath == "" || cfg.HostIDPath == "" {
		return nil, errors.New("server: the socket and host ID paths are required")
	}
	path, err := filepath.Abs(cfg.SocketPath)
	if err != nil {
		return nil, err
	}
	port := cfg.TailnetPort
	if port == "" {
		port = socket.TailnetPort
	}
	id, err := host.LoadOrCreateID(cfg.HostIDPath)
	if err != nil {
		return nil, fmt.Errorf("reading the host ID: %w", err)
	}
	s := &Server{
		host:          host.New(id, cfg.Probes),
		policyPath:    cfg.FleetPolicyPath,
		historyPath:   filepath.Join(filepath.Dir(cfg.HostIDPath), "jobs.json"),
		log:           cfg.Logger,
		uid:           os.Geteuid(),
		instanceID:    host.NewUUID(),
		pid:           os.Getpid(),
		startedAt:     time.Now().UTC().Truncate(time.Second),
		listeners:     []Listener{{Path: path, Admission: PeerCredentials, Primary: true}},
		tailnet:       tailnetListener{bound: map[netip.Addr]net.Listener{}},
		identifying:   make(chan struct{}, maxIdentifying),
		loopbackPeers: cfg.LoopbackPeers,
		tailnetAddrs:  cfg.TailnetAddrs,
		whois:         cfg.WhoIs,
		bus:           newBus(),
		providers:     map[string]*provider{},
		provLimits:    providerLimits{inFlight: providerInFlight, queue: providerQueue, timeout: providerTimeout},
		errc:          make(chan error, 2),
		closing:       make(chan struct{}),
	}
	if !cfg.LocalOnly {
		s.listeners = append(s.listeners, Listener{Port: port, Admission: TailscaleOwner})
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.tailnetAddrs == nil {
		s.tailnetAddrs = s.host.TailnetAddrs
	}
	if s.whois == nil {
		s.whois = tailscale.ReadWhoIs
	}
	for _, name := range []string{"server", "help", "host", capEvents, job.Capability} {
		s.AddCapability(name, func(context.Context) bool { return true })
	}
	s.jobs = job.NewEngine(s.ctx, func(ev job.Event) {
		if err := s.Publish(ev.Topic(), ev); err != nil {
			s.log.Warn("publishing a job event", "job_id", ev.JobID, "err", err)
		}
	})
	s.reg = rpc.NewWithConnection(s.hasCapability, func(ctx context.Context) rpc.Connection {
		return rpc.Connection{Local: isLocal(ctx), WebSocket: wsCallFromContext(ctx) != nil}
	})
	s.register()
	s.registerEvents()
	s.registerProviders()
	host.Register(s.reg, s.host)
	job.Register(s.reg, s.jobs)
	return s, nil
}

// InstanceID changes with each new server, including within one boot.
func (s *Server) InstanceID() string { return s.instanceID }

// HostID is the persistent identity pinned by coordinated changes.
func (s *Server) HostID() string { return s.host.ID }

// Hostname returns the local hostname before host.status has finished probing.
func (s *Server) Hostname() string { return s.host.Hostname() }

// Registry is the server's method registry, for adding methods before Start.
func (s *Server) Registry() *rpc.Registry { return s.reg }

// Jobs is the server's job engine, which methods that start long-running jobs
// use. Its jobs are canceled when Shutdown begins.
func (s *Server) Jobs() *job.Engine { return s.jobs }

// Logger is the server's logger, for what's registered on it.
func (s *Server) Logger() *slog.Logger { return s.log }

// Context is the server's lifetime: it's canceled when Shutdown begins, so
// background work started for the server stops with it.
func (s *Server) Context() context.Context { return s.ctx }

// Go runs f in the background with the server's lifetime, Context, which
// is canceled when Shutdown begins. Before Start, f waits for Start to
// begin serving; once Shutdown has begun, f never runs. Shutdown waits for
// f to return, so f must return promptly once its context is done.
func (s *Server) Go(f func(ctx context.Context)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closing:
		return
	default:
	}
	if !s.started {
		s.pending = append(s.pending, f)
		return
	}
	s.background.Go(func() { f(s.ctx) })
}

// capability is a capability and the probe that says whether it's live.
type capability struct {
	name  string
	probe func(ctx context.Context) bool
}

// AddCapability adds a capability whose probe reports whether it's live for
// the call in ctx. It gates the methods that need it and is listed in
// server.status and server.whoami while live. Adding a name again replaces
// its probe. Probes must be quick, and return once ctx is done: every gated
// call runs its own, and server.status and server.whoami run them all.
func (s *Server) AddCapability(name string, probe func(ctx context.Context) bool) {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	for i, c := range s.caps {
		if c.name == name {
			s.caps[i].probe = probe
			return
		}
	}
	s.caps = append(s.caps, capability{name, probe})
}

func (s *Server) hasCapability(ctx context.Context, name string) bool {
	s.capMu.RLock()
	i := slices.IndexFunc(s.caps, func(c capability) bool { return c.name == name })
	var probe func(context.Context) bool
	if i >= 0 {
		probe = s.caps[i].probe
	}
	s.capMu.RUnlock()
	return probe != nil && probe(ctx)
}

// probeWait bounds how long listing the capabilities waits for their
// probes; one that hasn't answered by then isn't listed.
var probeWait = 5 * time.Second

// capabilities are the capabilities live for the call in ctx, in the order
// they were added. Their probes run at once, so listing them takes as long
// as the slowest, up to probeWait or ctx's deadline.
func (s *Server) capabilities(ctx context.Context) []string {
	s.capMu.RLock()
	caps := slices.Clone(s.caps)
	s.capMu.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	// answers is buffered, so a probe answering late never blocks.
	answers := make(chan int, len(caps))
	for i, c := range caps {
		go func() {
			if c.probe(ctx) {
				answers <- i
			} else {
				answers <- -1
			}
		}()
	}
	isLive := make([]bool, len(caps))
wait:
	for range caps {
		select {
		case i := <-answers:
			if i >= 0 {
				isLive[i] = true
			}
		case <-ctx.Done():
			break wait
		}
	}
	live := []string{}
	for i, c := range caps {
		if isLive[i] {
			live = append(live, c.name)
		}
	}
	return live
}

// Listeners are where the server listens, server.sock first.
func (s *Server) Listeners() []Listener { return slices.Clone(s.listeners) }

// Start listens on server.sock and serves it in the background, and binds
// the tailnet listener at the machine's tailnet addresses, before it
// returns and then as Tailscale comes up and its addresses change. It fails
// only when server.sock can't listen: a machine off the tailnet still
// serves its own processes.
func (s *Server) Start() error {
	var local Listener
	for _, l := range s.listeners {
		if l.Admission == PeerCredentials {
			local = l
		}
	}
	ln, err := listenUnix(local.Path)
	if err != nil {
		return err
	}
	if err := s.jobs.Restore(s.historyPath, s.host.ID, func(err error) { s.log.Warn("job history", "err", err) }); err != nil {
		ln.Close()
		return err
	}
	removeOldServeSocket(filepath.Dir(local.Path), s.log)
	routes := s.routes()
	for _, l := range s.listeners {
		hs := &http.Server{
			BaseContext:       func(net.Listener) context.Context { return s.ctx },
			ReadHeaderTimeout: 10 * time.Second,
			ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		}
		s.servers = append(s.servers, hs)
		switch l.Admission {
		case PeerCredentials:
			hs.Handler = s.admitPeer(l, s.uid, routes)
			hs.ConnContext = peerConnContext
			s.serving.Go(func() {
				if err := hs.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
					s.errc <- fmt.Errorf("serving %s: %w", l.Path, err)
				}
			})
			s.log.Info("listening", "endpoint", l.Endpoint(), "admission", l.Admission)
		case TailscaleOwner:
			hs.Handler = s.withConsole(l, s.admitOwner(l, routes))
			hs.ConnContext = tailnetConnContext
			s.startTailnet(l, hs)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = true
	select {
	case <-s.closing:
	default:
		for _, f := range s.pending {
			s.background.Go(func() { f(s.ctx) })
		}
	}
	s.pending = nil
	return nil
}

// removeOldServeSocket removes a legacy serve.sock left beside server.sock
// in dir (see service.RemoveOldServe).
func removeOldServeSocket(dir string, log *slog.Logger) {
	path := filepath.Join(dir, "serve.sock")
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != os.ModeSocket {
		return
	}
	if err := os.Remove(path); err != nil {
		log.Warn("removing an older server's serve.sock", "path", path, "err", err)
		return
	}
	log.Info("removed an older server's serve.sock", "path", path)
}

// Shutdown cancels the calls and jobs in flight, stops serving, waits for
// those calls, jobs and background work (see Go) and closes WebSocket
// connections, until ctx is done.
// It returns once server.sock is closed and its file removed, and the
// tailnet listener closed.
func (s *Server) Shutdown(ctx context.Context) error {
	// Cancel the lifetime first, so a call that closing stops already sees
	// the server shutting down.
	s.cancel()
	s.mu.Lock()
	select {
	case <-s.closing:
	default:
		close(s.closing)
	}
	s.mu.Unlock()
	errs := make([]error, len(s.servers))
	done := make(chan struct{})
	go func() {
		var shutdowns sync.WaitGroup
		for i, hs := range s.servers {
			shutdowns.Go(func() { errs[i] = hs.Shutdown(ctx) })
		}
		shutdowns.Wait()
		s.serving.Wait()
		var rest sync.WaitGroup
		rest.Go(s.ws.Wait)
		rest.Go(s.jobs.Wait)
		rest.Go(s.background.Wait)
		rest.Wait()
		close(done)
	}()
	select {
	case <-done:
		return errors.Join(errs...)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run serves until ctx is done or serving fails, then shuts down.
func (s *Server) Run(ctx context.Context) error {
	if err := s.Start(); err != nil {
		// Nothing ran, and nothing tied to the lifetime may outlive it.
		s.cancel()
		return err
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-s.errc:
	}
	s.log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	return errors.Join(err, s.Shutdown(shutdownCtx))
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	if s.transferHome != "" {
		mux.HandleFunc("GET /transfer", s.handleTransfer)
	}
	mux.HandleFunc("POST /rpc", s.handleRPC)
	mux.HandleFunc("GET /ws", s.handleWS)
	mux.HandleFunc("GET /api/help", func(w http.ResponseWriter, r *http.Request) {
		catalog := s.callerRegistry(r.Context()).Catalog(r.Context())
		if s.allowHelp(w, r) {
			writeJSON(w, http.StatusOK, catalog)
		}
	})
	mux.HandleFunc("GET /llms.txt", func(w http.ResponseWriter, r *http.Request) {
		markdown := s.callerRegistry(r.Context()).Markdown(r.Context())
		if s.allowHelp(w, r) {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			io.WriteString(w, markdown)
		}
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if call, _ := CallFromContext(r.Context()); call.Caller.Admission == TailscaleNotify {
			writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "notification access only"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A destination constraint can only narrow an admitted request.
		receiver := ""
		if who, ok := r.Context().Value(connWhoKey{}).(*connWho); ok {
			receiver = who.verdict.binding.receiver
		}
		hostID := s.host.ID
		if call, _ := CallFromContext(r.Context()); call.Caller.Admission == TailscaleNotify {
			// A notification-only caller can pin the node, but cannot see the host ID.
			hostID = ""
		}
		for key, id := range map[string]string{rpc.HostHeader: hostID, rpc.NodeHeader: receiver} {
			if v := r.Header.Values(key); len(v) > 0 && (len(v) != 1 || v[0] != id || id == "") {
				writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "selected host identity changed"))
				return
			}
		}
		ctx := rpc.WithClientRevision(r.Context(), r.Header.Values(rpc.RevisionHeader))
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Catalog generation can block on a capability probe. Unlike a dispatched
// mutation, a help read can report refusal without implying lost work.
func (s *Server) allowHelp(w http.ResponseWriter, r *http.Request) bool {
	if status, denied := s.recheckTailnet(r.Context(), true); denied != nil {
		w.Header().Set("Connection", "close")
		writeError(w, status, denied)
		return false
	}
	return true
}

func (s *Server) handleRPC(w http.ResponseWriter, r *http.Request) {
	if status, e := checkCrossSite(r); e != nil {
		writeError(w, status, e)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, rpc.Errorf(rpc.CodeBadRequest, "the request is larger than %d bytes", maxRequest))
			return
		}
		writeError(w, http.StatusBadRequest, rpc.Errorf(rpc.CodeBadRequest, "reading the request: %v", err))
		return
	}
	// A grant can change while reading a request or waiting for a result.
	if status, denied := s.recheckTailnet(r.Context(), false); denied != nil {
		w.Header().Set("Connection", "close")
		writeError(w, status, denied)
		return
	}
	resp := s.callerRegistry(r.Context()).Handle(r.Context(), body)
	if _, denied := s.recheckTailnet(r.Context(), true); denied != nil {
		// Dispatch may have accepted a change. A 403 would falsely tell
		// clients the request was refused before dispatch.
		panic(http.ErrAbortHandler)
	}
	if resp == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// checkCrossSite refuses a POST /rpc a browser could have sent on a web
// page's behalf: one that isn't JSON, which a form can't send, or that a
// browser marks as coming from another site.
func checkCrossSite(r *http.Request) (int, *rpc.Error) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return http.StatusUnsupportedMediaType, rpc.NewError(rpc.CodeBadRequest, "POST /rpc needs Content-Type: application/json")
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		return http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "POST /rpc refuses requests from other sites")
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
			return http.StatusForbidden, rpc.Errorf(rpc.CodeRefused, "POST /rpc refuses requests from other origins, such as %q", origin)
		}
	}
	return 0, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(data, '\n'))
}

// writeError answers a request that never reached the registry with a
// JSON-RPC error response.
func writeError(w http.ResponseWriter, status int, e *rpc.Error) {
	writeJSON(w, status, rpc.Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: e})
}
