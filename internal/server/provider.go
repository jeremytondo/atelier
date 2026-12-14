package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Providers: reverse RPC over /ws.
//
// A local client, such as Atelier.app, connects to server.sock's /ws and
// calls provider.register to offer a namespace of methods, such as mac.*.
// They join the registry like any other method, gated by a capability named
// after the namespace, so help.all, /api/help and /llms.txt describe them and
// server.status lists the capability while the provider is connected. A call
// to one, from either listener and subject to its usual admission, is sent to
// the provider as a JSON-RPC request with an id such as "fwd_42", and the
// provider's result is checked against its schema before it reaches the caller.
// The caller's context and admission stay with the call.
//
// A provider's connection forwards at most providerInFlight calls at once,
// with up to providerQueue more waiting; past that, calls fail with
// unavailable. Each call waits up to the server's provider timeout, or its
// caller's deadline if that's sooner, and fails with timeout after. When the
// provider unregisters or disconnects, its methods and capability go, and
// the calls it hadn't answered fail with unavailable.

const (
	// providerInFlight bounds the calls forwarded to one provider connection
	// and not yet answered, and providerQueue the calls waiting for one of
	// those slots.
	providerInFlight = 16
	providerQueue    = 64
	// providerTimeout bounds how long a forwarded call waits, queued and in
	// flight, unless its caller's deadline is sooner.
	providerTimeout = 30 * time.Second
	// maxProvidedMethods bounds the methods one namespace may offer.
	maxProvidedMethods = 64
)

// namespaceName is a provider's namespace: one snake_case segment.
var namespaceName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// reservedNamespaces are the built-in namespaces no provider may take, even
// on a server where their methods aren't registered.
var reservedNamespaces = []string{
	"server", "help", "host", "events", "event", "job", "os", "fleet", "mise",
	"service", "rex", "t3", "provider", "systemd", "launchd", "api",
}

// providerLimits are a server's limits on forwarded calls, which tests
// lower.
type providerLimits struct {
	inFlight, queue int
	timeout         time.Duration
}

// provider is the namespace one /ws connection provides, and the calls
// forwarded to it and not yet answered. A successful provider.register makes
// one; unregistering closes it, and registering again makes a new one.
type provider struct {
	conn      *wsConn
	namespace string
	methods   []string
	// admitted holds a token for each forwarded call in flight or waiting
	// for a slot, and slots one for each call in flight.
	admitted chan struct{}
	slots    chan struct{}

	mu      sync.Mutex
	pending map[string]chan providerReply

	// done is closed when the namespace is unregistered, which fails the
	// calls still waiting on the provider.
	done chan struct{}
}

func (p *provider) closed() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// providerReply is a provider's answer to a forwarded call.
type providerReply map[string]json.RawMessage

// ProviderAccess is independent of whether the method mutates state.
type ProviderAccess string

const (
	admitted  ProviderAccess = "admitted"
	localOnly ProviderAccess = "local_only"
)

func (ProviderAccess) JSONSchema() *rpc.Schema {
	return &rpc.Schema{Type: "string", Enum: []string{string(admitted), string(localOnly)}}
}

// ProvidedMethod describes a method a provider offers.
type ProvidedMethod struct {
	Name         string            `json:"name" doc:"namespace.method in snake_case, such as mac.notify. It must be in the registered namespace."`
	Summary      string            `json:"summary,omitempty" doc:"One line on what the method does."`
	Description  string            `json:"description,omitempty"`
	Safety       rpc.Safety        `json:"safety" doc:"read_only or mutating."`
	Access       ProviderAccess    `json:"access" doc:"admitted for all admitted callers or local_only for server.sock."`
	ParamsSchema json.RawMessage   `json:"params_schema,omitempty" doc:"JSON Schema of the params: an object schema. It's closed: additionalProperties must be false or absent, which means false, and nested objects with properties are closed too unless they say otherwise. Absent means the method takes no params."`
	ResultSchema json.RawMessage   `json:"result_schema" doc:"JSON Schema of the result. A top-level type is required. Use additionalProperties: false to reject extra fields."`
	Notes        []string          `json:"notes,omitempty"`
	Examples     []ProvidedExample `json:"examples,omitempty" doc:"Sample calls, checked against the schemas."`
}

// ProvidedExample is a sample call of a provided method.
type ProvidedExample struct {
	Title  string          `json:"title,omitempty"`
	Params json.RawMessage `json:"params,omitempty" doc:"The params object. Absent means no params."`
	Result json.RawMessage `json:"result,omitempty"`
}

// RegisterParams is provider.register's params.
type RegisterParams struct {
	Namespace string           `json:"namespace" doc:"The namespace to provide: one snake_case segment, such as mac, that no built-in or other provider uses."`
	Methods   []ProvidedMethod `json:"methods" doc:"The methods to offer, each named namespace.method."`
}

// Registered is provider.register's result.
type Registered struct {
	Registered bool     `json:"registered" doc:"Always true."`
	Namespace  string   `json:"namespace"`
	Methods    []string `json:"methods" doc:"The methods now offered, sorted."`
}

// UnregisterParams is provider.unregister's params.
type UnregisterParams struct {
	Namespace string `json:"namespace" doc:"The namespace this connection provides."`
}

// Unregistered is provider.unregister's result.
type Unregistered struct {
	Unregistered bool `json:"unregistered" doc:"Always true."`
}

// ProviderEvent is the data of provider.registered and provider.unregistered
// events.
type ProviderEvent struct {
	Namespace string   `json:"namespace"`
	Methods   []string `json:"methods"`
	// Reason says why a namespace was unregistered: unregistered or
	// disconnected.
	Reason string `json:"reason,omitempty"`
}

func (s *Server) registerProviders() {
	rpc.Register(s.reg, rpc.Spec{
		Name:    "provider.register",
		Summary: "Offer a namespace of methods that this connection answers.",
		Description: "Only for local callers on server.sock, over GET /ws. The methods join the catalog, gated by a capability named after the namespace, " +
			`and each allowed call to one reaches this connection as a JSON-RPC request with an id such as "fwd_42", which it answers with a response carrying the same id.`,
		Notes: []string{
			"A peer gets refused. A local POST fails with not_supported because the provider answers calls on the same WebSocket.",
			"Declare access on every method. The server enforces local_only before forwarding, including on relayed calls. Safety alone grants no access.",
			"The namespace must be one snake_case segment that no built-in namespace (server, help, host, events, job, os, fleet, mise, service, rex, t3, provider, ...) or other provider uses; otherwise it's refused. A connection provides one namespace at a time.",
			"Params schemas are closed objects: unknown params are rejected before a call is forwarded. Schemas may use type, format (date-time), description, properties, required, additionalProperties, items, nullable, enum (distinct strings), minimum and maximum (signed 64-bit integer bounds), and oneOf (each branch requires one distinct optional property).",
			fmt.Sprintf("The provider's own calls over its connection are limited to %d in flight; past that they fail with unavailable rather than wait, so its answers keep being read.", wsMaxCalls),
			fmt.Sprintf("A provider answers at most %d forwarded calls at once, with %d more queued; past that, calls fail with unavailable. A call not answered within %s, or its caller's deadline, fails with timeout.", providerInFlight, providerQueue, providerTimeout),
			"Every successful reply is checked against result_schema. A mismatch fails with internal. A mutation may already have taken effect, so check before retrying.",
			"An error response's data.code must be one of the catalog's error codes, and is passed to the caller; any other fails the call with internal.",
			"When the connection ends, its methods and capability go, and the calls it hadn't answered fail with unavailable. provider.registered and provider.unregistered events announce the changes.",
		},
		Examples: []rpc.Example{{
			Title: "Offer mac.notify",
			Params: RegisterParams{Namespace: "mac", Methods: []ProvidedMethod{{
				Name:         "mac.notify",
				Summary:      "Show a macOS notification.",
				Safety:       rpc.Mutating,
				Access:       admitted,
				ParamsSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"},"body":{"type":"string"}},"required":["title"]}`),
				ResultSchema: json.RawMessage(`{"type":"object","properties":{"delivered":{"type":"boolean"}},"required":["delivered"]}`),
			}}},
			Result: Registered{Registered: true, Namespace: "mac", Methods: []string{"mac.notify"}},
		}},
		Safety:        rpc.Mutating,
		LocalOnly:     true,
		WebSocketOnly: true,
	}, s.providerRegister)

	rpc.Register(s.reg, rpc.Spec{
		Name:        "provider.unregister",
		Summary:     "Stop offering the namespace this connection provides.",
		Description: "Only for local callers on server.sock, over GET /ws. Calls the provider hadn't answered fail with unavailable. Disconnecting unregisters too.",
		Examples: []rpc.Example{
			{Title: "Unregister mac", Params: UnregisterParams{Namespace: "mac"}, Result: Unregistered{Unregistered: true}},
		},
		Safety:        rpc.Mutating,
		LocalOnly:     true,
		WebSocketOnly: true,
	}, func(ctx context.Context, p UnregisterParams) (Unregistered, error) {
		wc := wsCallFromContext(ctx)
		s.provMu.Lock()
		defer s.provMu.Unlock()
		prov := wc.conn.provider.Load()
		if prov == nil || prov.closed() || prov.namespace != p.Namespace {
			return Unregistered{}, rpc.Errorf(rpc.CodeNotFound, "this connection doesn't provide namespace %q", p.Namespace).WithField("namespace")
		}
		s.unregisterLocked(prov, "unregistered")
		return Unregistered{Unregistered: true}, nil
	})
}

// ParseProviderRegistration parses a provider.register params JSON payload
// (such as mac/Sources/AtelierKit/Provider/provider-register.json) into its
// namespace and validated registry methods, each gated by a capability named
// after the namespace. Returned methods carry a placeholder handler and are
// intended for offline catalog inspection and reference generation.
func ParseProviderRegistration(data []byte) (string, []rpc.Method, error) {
	if err := rpc.SchemaFor[RegisterParams]().ValidateParams(data); err != nil {
		return "", nil, err
	}
	var p RegisterParams
	if err := json.Unmarshal(data, &p); err != nil {
		return "", nil, fmt.Errorf("decoding provider registration: %w", err)
	}
	methods, _, err := buildProvidedMethods(p)
	if err != nil {
		return "", nil, err
	}
	for i := range methods {
		methods[i].Handler = func(context.Context, json.RawMessage) (any, error) {
			return nil, rpc.NewError(rpc.CodeNotSupported, "offline provider method")
		}
	}
	return p.Namespace, methods, nil
}

func buildProvidedMethods(p RegisterParams) ([]rpc.Method, []string, error) {
	ns := p.Namespace
	if !namespaceName.MatchString(ns) {
		return nil, nil, rpc.NewError(rpc.CodeBadRequest, "namespace must be one snake_case segment of up to 32 characters, such as mac").WithField("namespace")
	}
	switch n := len(p.Methods); {
	case n == 0:
		return nil, nil, rpc.NewError(rpc.CodeBadRequest, "methods must offer at least one method").WithField("methods")
	case n > maxProvidedMethods:
		return nil, nil, rpc.Errorf(rpc.CodeBadRequest, "methods may offer at most %d methods", maxProvidedMethods).WithField("methods")
	}
	methods := make([]rpc.Method, 0, len(p.Methods))
	names := make([]string, 0, len(p.Methods))
	for i, pm := range p.Methods {
		field := fmt.Sprintf("methods[%d]", i)
		if !strings.HasPrefix(pm.Name, ns+".") {
			return nil, nil, rpc.Errorf(rpc.CodeBadRequest, "method %q must be in namespace %q, as %s.<name>", pm.Name, ns, ns).WithField(field + ".name")
		}
		if slices.Contains(names, pm.Name) {
			return nil, nil, rpc.Errorf(rpc.CodeBadRequest, "method %q is listed twice", pm.Name).WithField(field + ".name")
		}
		m, err := providedMethod(pm, field)
		if err != nil {
			return nil, nil, err
		}
		m.Capability = ns
		names = append(names, pm.Name)
		methods = append(methods, m)
	}
	slices.Sort(names)
	return methods, names, nil
}

func (s *Server) providerRegister(ctx context.Context, p RegisterParams) (Registered, error) {
	wc := wsCallFromContext(ctx)
	ns := p.Namespace
	methods, names, buildErr := buildProvidedMethods(p)
	if buildErr != nil {
		return Registered{}, buildErr
	}

	s.provMu.Lock()
	defer s.provMu.Unlock()
	c := wc.conn
	if c.ctx.Err() != nil {
		// The connection has ended, and its cleanup may already have run.
		return Registered{}, rpc.NewError(rpc.CodeUnavailable, "the connection has closed")
	}
	if cur := c.provider.Load(); cur != nil && !cur.closed() {
		return Registered{}, rpc.Errorf(rpc.CodeRefused, "this connection already provides namespace %q; unregister it first", cur.namespace).WithField("namespace")
	}
	if err := s.namespaceFree(ns); err != nil {
		return Registered{}, err
	}
	prov := &provider{
		conn:      c,
		namespace: ns,
		methods:   names,
		admitted:  make(chan struct{}, s.provLimits.inFlight+s.provLimits.queue),
		slots:     make(chan struct{}, s.provLimits.inFlight),
		pending:   map[string]chan providerReply{},
		done:      make(chan struct{}),
	}
	for i := range methods {
		m := &methods[i]
		m.Handler = func(ctx context.Context, params json.RawMessage) (any, error) {
			return s.forward(ctx, prov, m, params)
		}
	}
	if i, err := s.reg.AddBatch(methods); err != nil {
		return Registered{}, rpc.Errorf(rpc.CodeBadRequest, "%v", strings.TrimPrefix(err.Error(), "rpc: ")).WithField(fmt.Sprintf("methods[%d]", i))
	}
	// Only now is the connection a provider, so a failed registration
	// leaves it an ordinary client.
	c.provider.Store(prov)
	s.providers[ns] = prov
	s.AddCapability(ns, func(context.Context) bool { return !prov.closed() })
	s.log.Info("provider registered", "namespace", ns, "methods", names)
	if err := s.Publish("provider.registered", ProviderEvent{Namespace: ns, Methods: names}); err != nil {
		s.log.Warn("publishing provider.registered", "err", err)
	}
	return Registered{Registered: true, Namespace: ns, Methods: names}, nil
}

// namespaceFree refuses a namespace that's built in, has methods or a
// capability, or another provider holds. s.provMu must be held.
func (s *Server) namespaceFree(ns string) error {
	refuse := func(why string) error {
		return rpc.Errorf(rpc.CodeRefused, "namespace %q %s; pick another", ns, why).WithField("namespace")
	}
	if slices.Contains(reservedNamespaces, ns) {
		return refuse("is built in")
	}
	if _, taken := s.providers[ns]; taken {
		return refuse("is provided by another connection")
	}
	if slices.ContainsFunc(s.reg.Names(), func(name string) bool { return strings.HasPrefix(name, ns+".") }) {
		return refuse("has built-in methods")
	}
	s.capMu.RLock()
	defer s.capMu.RUnlock()
	if slices.ContainsFunc(s.caps, func(c capability) bool { return c.name == ns }) {
		return refuse("names a built-in capability")
	}
	return nil
}

// providedMethod turns a provided method's description into a registry
// method, without its handler and capability. field is its path in params.
func providedMethod(pm ProvidedMethod, field string) (rpc.Method, error) {
	if pm.Safety != rpc.ReadOnly && pm.Safety != rpc.Mutating {
		return rpc.Method{}, rpc.Errorf(rpc.CodeBadRequest, "safety must be %s or %s", rpc.ReadOnly, rpc.Mutating).WithField(field + ".safety")
	}
	if pm.Access != admitted && pm.Access != localOnly {
		return rpc.Method{}, rpc.Errorf(rpc.CodeBadRequest, "access must be %s or %s", admitted, localOnly).WithField(field + ".access")
	}
	summary := pm.Summary
	if summary == "" {
		summary = "Provided by a local client."
	}
	params := &rpc.Schema{Type: "object", AdditionalProperties: false}
	if !isAbsent(pm.ParamsSchema) {
		var e *rpc.Error
		if params, e = rpc.ParseSchema(pm.ParamsSchema); e != nil {
			return rpc.Method{}, rpc.NewError(rpc.CodeBadRequest, "params_schema: "+e.Message).WithField(field + ".params_schema")
		}
		if params.Type != "object" {
			return rpc.Method{}, rpc.NewError(rpc.CodeBadRequest, `params_schema must have type "object"`).WithField(field + ".params_schema")
		}
		if params.AdditionalProperties != nil && params.AdditionalProperties != false {
			return rpc.Method{}, rpc.NewError(rpc.CodeBadRequest, "params_schema must be closed: additionalProperties must be false or absent").WithField(field + ".params_schema")
		}
		// The params object is closed even without properties.
		params.AdditionalProperties = false
		closeObjects(params)
	}
	if isAbsent(pm.ResultSchema) {
		return rpc.Method{}, rpc.NewError(rpc.CodeBadRequest, "result_schema is required").WithField(field + ".result_schema")
	}
	result, e := rpc.ParseSchema(pm.ResultSchema)
	if e != nil {
		return rpc.Method{}, rpc.NewError(rpc.CodeBadRequest, "result_schema: "+e.Message).WithField(field + ".result_schema")
	}
	if result.Type == "" {
		return rpc.Method{}, rpc.NewError(rpc.CodeBadRequest, "result_schema must declare a type").WithField(field + ".result_schema")
	}
	examples := make([]rpc.Example, 0, len(pm.Examples))
	for _, ex := range pm.Examples {
		var res any
		if len(ex.Result) != 0 { // An explicit null is a result too.
			res = ex.Result
		}
		var par any // absent params are checked as {}
		if !isAbsent(ex.Params) {
			par = ex.Params
		}
		examples = append(examples, rpc.Example{Title: ex.Title, Params: par, Result: res})
	}
	return rpc.Method{
		Spec: rpc.Spec{
			Name:        pm.Name,
			Summary:     summary,
			Description: pm.Description,
			Notes:       pm.Notes,
			Examples:    examples,
			Safety:      pm.Safety,
			LocalOnly:   pm.Access == localOnly,
		},
		Params:   params,
		Result:   result,
		Provided: true,
	}, nil
}

func isAbsent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// closeObjects closes every object schema in s that lists properties and
// doesn't say whether it takes others, as Go structs' schemas are.
func closeObjects(s *rpc.Schema) {
	if s == nil {
		return
	}
	if s.Type == "object" && s.Properties != nil && s.AdditionalProperties == nil {
		s.AdditionalProperties = false
	}
	for _, p := range s.Properties {
		closeObjects(p)
	}
	if extra, ok := s.AdditionalProperties.(*rpc.Schema); ok {
		closeObjects(extra)
	}
	closeObjects(s.Items)
}

// unregisterLocked removes a provider's methods and capability, closes it,
// which fails the calls waiting on it, and announces it. s.provMu must be
// held.
func (s *Server) unregisterLocked(p *provider, reason string) {
	for _, name := range p.methods {
		s.reg.Remove(name)
	}
	s.removeCapability(p.namespace)
	delete(s.providers, p.namespace)
	close(p.done)
	s.log.Info("provider unregistered", "namespace", p.namespace, "reason", reason)
	if err := s.Publish("provider.unregistered", ProviderEvent{Namespace: p.namespace, Methods: p.methods, Reason: reason}); err != nil {
		s.log.Warn("publishing provider.unregistered", "err", err)
	}
}

// dropProvider unregisters whatever c provides, once c has ended. It takes
// s.provMu before looking, so a provider.register racing the disconnect
// either sees the connection has ended or is seen here.
func (s *Server) dropProvider(c *wsConn) {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if p := c.provider.Load(); p != nil && !p.closed() {
		s.unregisterLocked(p, "disconnected")
	}
}

// removeCapability removes a capability AddCapability added.
func (s *Server) removeCapability(name string) {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	s.caps = slices.DeleteFunc(s.caps, func(c capability) bool { return c.name == name })
}

// forward sends a call to a provided method to its provider and waits for
// the answer.
func (s *Server) forward(ctx context.Context, p *provider, m *rpc.Method, params json.RawMessage) (json.RawMessage, error) {
	method := m.Name
	timeout := s.provLimits.timeout
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	gone := func() *rpc.Error {
		return rpc.Errorf(rpc.CodeUnavailable, "%s's provider disconnected or unregistered before answering", method)
	}
	expired := func() *rpc.Error {
		switch {
		case ctx.Err() != context.DeadlineExceeded:
			return rpc.AsError(ctx.Err())
		case caller.Err() == context.DeadlineExceeded:
			return rpc.Errorf(rpc.CodeTimeout, "%s's provider didn't answer before the caller's deadline", method)
		}
		return rpc.Errorf(rpc.CodeTimeout, "%s's provider didn't answer in time (at most %s)", method, timeout)
	}

	if p.closed() {
		return nil, gone()
	}
	select {
	case p.admitted <- struct{}{}:
	default:
		return nil, rpc.Errorf(rpc.CodeUnavailable, "%s's provider has too many calls waiting; try again shortly", method)
	}
	defer func() { <-p.admitted }()
	select {
	case p.slots <- struct{}{}:
	case <-p.done:
		return nil, gone()
	case <-ctx.Done():
		return nil, expired()
	}
	defer func() { <-p.slots }()

	if who, ok := ctx.Value(connWhoKey{}).(*connWho); ok && who.verdict.policy.VMNode != "" && who.verdict.policy != s.Policy() {
		return nil, rpc.NewError(rpc.CodeRefused, "fleet grant changed")
	}
	id := "fwd_" + strconv.FormatUint(s.fwdSeq.Add(1), 10)
	reply := make(chan providerReply, 1)
	p.mu.Lock()
	p.pending[id] = reply
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()

	msg, err := json.Marshal(rpc.Request{JSONRPC: "2.0", ID: json.RawMessage(strconv.Quote(id)), Method: method, Params: params})
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeInternal, "encoding the forwarded call: %v", err)
	}
	select {
	case p.conn.out <- msg:
	case <-p.conn.ctx.Done():
		return nil, gone()
	case <-p.done:
		return nil, gone()
	case <-ctx.Done():
		return nil, expired()
	}
	select {
	case r := <-reply:
		return parseReply(m, r)
	case <-p.done:
		return nil, uncertain(m, gone())
	case <-ctx.Done():
		return nil, uncertain(m, expired())
	}
}

// Once queued for writing, a mutation can run even if its answer is lost
// or invalid. A genuine provider error passes through without this warning.
func uncertain(m *rpc.Method, e *rpc.Error) *rpc.Error {
	if m.Safety == rpc.Mutating {
		e.Message += ". The change may have taken effect. Check before retrying."
	}
	return e
}

// deliver hands a message from a provider's connection to the forwarded call
// it answers, if it's a response: a JSON object without a method. It
// reports false for anything else, which is handled as a request. A
// response to no waiting call, such as one that timed out or one that came
// after unregistering, is dropped, and so is one without a unique string id.
func (s *Server) deliver(p *provider, data []byte) bool {
	resp, _ := rpc.DecodeObject(data)
	if resp == nil {
		return false
	}
	if _, isRequest := resp["method"]; isRequest {
		return false
	}
	var id string
	// A repeated id has no value. Other duplicates fail only the named call.
	if json.Unmarshal(resp["id"], &id) != nil || id == "" {
		s.log.Warn("dropped a provider response without a unique string id", "len", len(data))
		return true
	}
	p.mu.Lock()
	reply, ok := p.pending[id]
	delete(p.pending, id)
	p.mu.Unlock()
	if !ok {
		s.log.Debug("dropped a provider response to no waiting call", "len", len(data))
		return true
	}
	reply <- resp
	return true
}

// Check the reply on the waiting call, keeping the connection free to read
// other replies. Never include provider result values or keys in diagnostics.
func parseReply(m *rpc.Method, resp providerReply) (json.RawMessage, error) {
	invalid := func(why string) (json.RawMessage, error) {
		return nil, uncertain(m, rpc.Errorf(rpc.CodeInternal, "%s: %s", m.Name, why))
	}
	for k, v := range resp {
		if v == nil {
			return invalid("the provider response has a repeated field")
		}
		if k != "jsonrpc" && k != "id" && k != "result" && k != "error" {
			return invalid("the provider response has an unknown field")
		}
	}
	result, errData := resp["result"], resp["error"]
	var version string
	switch {
	case json.Unmarshal(resp["jsonrpc"], &version) != nil || version != "2.0":
		return invalid(`the provider response must have "jsonrpc": "2.0"`)
	case (result == nil) == (errData == nil):
		return invalid("the provider response must have exactly one of result and error")
	case result != nil:
		if !m.Result.Matches(result) {
			return invalid("the provider result does not match result_schema")
		}
		return result, nil
	}
	e, data := rpc.DecodeErrorFields(errData)
	if e == nil {
		return invalid("the provider error isn't a JSON-RPC error object")
	}
	if json.Unmarshal(data["code"], &e.Data.Code) != nil || !e.Data.Code.Known() {
		return invalid("the provider returned an unknown error code")
	}
	if field := data["field"]; field != nil && (field[0] != '"' || json.Unmarshal(field, &e.Data.Field) != nil) {
		return invalid("the provider error field must be a string")
	}
	return nil, rpc.NewError(e.Data.Code, e.Message).WithField(e.Data.Field)
}
