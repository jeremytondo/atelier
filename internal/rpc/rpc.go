// Package rpc is Atelier's self-describing JSON-RPC 2.0 method registry.
//
// One Registry drives everything about a method: dispatch, strict params
// validation, access and capability checks, the JSON Schemas of its params and result,
// and the catalog served by help.all, help.method and /llms.txt. Because all
// of those read the same registered Method, they can't drift apart.
//
// The server supplies connection facts from its admitted request context.
// Clients cannot select a listener or transport through RPC params.
package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Safety says whether a method changes anything.
type Safety string

// Every method is one or the other.
const (
	ReadOnly Safety = "read_only"
	Mutating Safety = "mutating"
)

// Spec documents a method. It's everything an agent needs to call the method
// correctly, apart from the schemas, which come from the Go types.
type Spec struct {
	// Name is namespace.method in snake_case, such as "os.update".
	Name string
	// Summary is one line on what the method does.
	Summary string
	// Description says more, when one line isn't enough.
	Description string
	// Notes are caveats and conventions worth knowing before calling.
	Notes []string
	// Examples are sample calls. Their params and results are checked against
	// the method's schemas at registration, so they can't go stale.
	Examples []Example
	Safety   Safety
	// By default any admitted caller can use POST or WebSocket.
	LocalOnly     bool
	WebSocketOnly bool
	// RequireRevision checks the caller's wire contract before dispatch.
	RequireRevision bool
	// Capability, if set, must also be live for the call.
	Capability string
}

// Example is a sample call. Params and Result are anything that marshals to
// JSON, such as the method's own params and result types.
type Example struct {
	Title  string
	Params any
	Result any
}

// Method is a registered method. Register builds one from typed Go functions;
// Add takes one directly, for methods whose schemas aren't Go types, such as
// those a provider registers at runtime.
type Method struct {
	Spec
	// Params and Result are the JSON Schemas of the params object and the
	// result. Params must be an object schema.
	Params *Schema
	Result *Schema
	// Provided methods check examples like live provider replies, including
	// explicit nulls. Native Go examples keep their existing null conventions.
	Provided bool
	// Handler runs the method. Its params have already been validated
	// against the Params schema; whatever it returns is marshaled as the
	// result.
	Handler func(ctx context.Context, params json.RawMessage) (any, error)

	examples []ExampleDoc
}

// Handler is a typed method implementation. It gets its params decoded.
type Handler[P, R any] func(ctx context.Context, params P) (R, error)

// CapabilityFunc reports whether a capability is live for the call in ctx,
// so the set can change as integrations come and go, and differ by listener.
type CapabilityFunc func(ctx context.Context, capability string) bool

// Connection describes the current call. The zero value grants neither
// local access nor a WebSocket, including for calls made in process.
type Connection struct {
	Local     bool
	WebSocket bool
}

// Registry holds the methods a server offers. It's safe for concurrent use,
// including adding and removing methods while calls are dispatched.
type Registry struct {
	hasCapability CapabilityFunc
	connection    func(context.Context) Connection

	mu      sync.RWMutex
	methods map[string]*Method
}

// New returns a registry that checks capabilities with hasCapability, which
// may be nil if no methods need a capability. Calls are in process.
func New(hasCapability CapabilityFunc) *Registry {
	return NewWithConnection(hasCapability, nil)
}

// NewWithConnection is like New for a server that can identify the caller
// and transport from the request context. A nil callback grants neither
// local nor WebSocket access.
func NewWithConnection(hasCapability CapabilityFunc, connection func(context.Context) Connection) *Registry {
	if hasCapability == nil {
		hasCapability = func(context.Context, string) bool { return false }
	}
	if connection == nil {
		connection = func(context.Context) Connection { return Connection{} }
	}
	r := &Registry{hasCapability: hasCapability, connection: connection, methods: map[string]*Method{}}
	registerHelp(r)
	return r
}

// Register adds a method implemented by a typed Go function. Its schemas are
// generated from P and R (see SchemaFor); P must be a struct. It panics if
// the method is invalid (see Add), as registration happens at startup.
func Register[P, R any](r *Registry, spec Spec, h Handler[P, R]) {
	if t := reflect.TypeFor[P](); t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("rpc: method %q: params type %s must be a struct", spec.Name, t))
	}
	m := Method{
		Spec:   spec,
		Params: SchemaFor[P](),
		Result: SchemaFor[R](),
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var params P
			if err := decodeStrict(raw, &params); err != nil {
				return nil, err
			}
			return h(ctx, params)
		},
	}
	if err := r.Add(m); err != nil {
		panic(err)
	}
}

var methodName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

// Add adds a method. It fails if the name is malformed or taken, the method
// lacks a summary, safety tag, schema or handler, or an example doesn't match
// the schemas.
func (r *Registry) Add(m Method) error {
	_, err := r.AddBatch([]Method{m})
	return err
}

// AddBatch adds all methods together or none. On failure it returns the
// index of the offending method and the error. On success it returns -1, nil.
func (r *Registry) AddBatch(methods []Method) (int, error) {
	// Prepare private copies before locking. Examples can run custom marshalers.
	methods = slices.Clone(methods)
	seen := make(map[string]bool, len(methods))
	for i := range methods {
		m := &methods[i]
		if seen[m.Name] {
			return i, fmt.Errorf("rpc: method %q is listed twice", m.Name)
		}
		seen[m.Name] = true
		if err := m.prepare(); err != nil {
			return i, fmt.Errorf("rpc: method %q: %w", m.Name, err)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for i, m := range methods {
		if _, taken := r.methods[m.Name]; taken {
			return i, fmt.Errorf("rpc: method %q is already registered", m.Name)
		}
	}
	for i := range methods {
		r.methods[methods[i].Name] = &methods[i]
	}
	return -1, nil
}

// Remove removes a method, reporting whether it was registered.
func (r *Registry) Remove(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.methods[name]
	delete(r.methods, name)
	return ok
}

// Names are the registered methods' names, sorted.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.methods))
	for name := range r.methods {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (m *Method) prepare() error {
	switch {
	case !methodName.MatchString(m.Name):
		return errors.New("name must be namespace.method in snake_case")
	case m.Summary == "":
		return errors.New("summary is missing")
	case m.Safety != ReadOnly && m.Safety != Mutating:
		return fmt.Errorf("safety must be %q or %q", ReadOnly, Mutating)
	case m.Params == nil || m.Params.Type != "object":
		return errors.New("params schema must be an object")
	case m.Result == nil:
		return errors.New("result schema is missing")
	case m.Handler == nil:
		return errors.New("handler is missing")
	}
	m.Notes = slices.Clone(m.Notes)
	m.examples = nil
	validateResult := m.Result.validateResultExample
	if m.Provided {
		validateResult = m.Result.validate
	}
	for i, ex := range m.Examples {
		doc := ExampleDoc{Title: ex.Title}
		var err error
		if doc.Params, err = marshalExample(ex.Params, m.Params.validate); err != nil {
			return fmt.Errorf("example %d params: %w", i, err)
		}
		if ex.Result != nil {
			if doc.Result, err = marshalExample(ex.Result, validateResult); err != nil {
				if m.Provided {
					// The validator's field path can contain private result keys.
					return fmt.Errorf("example %d result does not match result_schema", i)
				}
				return fmt.Errorf("example %d result: %w", i, err)
			}
		}
		m.examples = append(m.examples, doc)
	}
	return nil
}

func marshalExample(v any, validate func([]byte) *Error) (json.RawMessage, error) {
	if v == nil {
		v = struct{}{}
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if err := validate(data); err != nil {
		return nil, err
	}
	return data, nil
}

// Request is a JSON-RPC 2.0 request. A request without an id is a
// notification, which gets no response.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is a JSON-RPC 2.0 response: exactly one of Result and Error is
// set.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

var null = json.RawMessage("null")

// Handle dispatches one JSON-RPC 2.0 request and returns its response, or nil
// for a notification. Malformed JSON fails with -32700, a malformed request
// with -32600, both with data.code bad_request. Batches aren't supported.
func (r *Registry) Handle(ctx context.Context, body []byte) *Response {
	req, err := parseRequest(body)
	if err != nil {
		return &Response{JSONRPC: "2.0", ID: null, Error: err}
	}
	result, callErr := r.Call(ctx, req.Method, req.Params)
	if req.ID == nil {
		return nil
	}
	resp := &Response{JSONRPC: "2.0", ID: req.ID}
	if callErr != nil {
		resp.Error = AsError(callErr)
	} else {
		resp.Result = result
	}
	return resp
}

func parseRequest(body []byte) (*Request, *Error) {
	if !json.Valid(body) {
		e := NewError(CodeBadRequest, "parse error: the request isn't valid JSON")
		e.Code = rpcParseError
		return nil, e
	}
	invalid := func(format string, args ...any) *Error {
		e := Errorf(CodeBadRequest, "invalid request: "+format, args...)
		e.Code = rpcInvalidRequest
		return e
	}
	body = bytes.TrimSpace(body)
	if body[0] == '[' {
		return nil, invalid("batch requests aren't supported")
	}
	if body[0] != '{' {
		return nil, invalid("a request must be a JSON object")
	}
	// Read the envelope one key at a time so neither repeated nor miscased
	// keys can overwrite earlier values. Keep params raw for Call, which
	// reports parameter errors against the request's id and method.
	var req Request
	fields := map[string]any{
		"jsonrpc": &req.JSONRPC,
		"id":      &req.ID,
		"method":  &req.Method,
		"params":  &req.Params,
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.Token() // {, already checked by json.Valid
	for dec.More() {
		key, _ := dec.Token()
		name := key.(string)
		dst, ok := fields[name]
		if !ok {
			return nil, invalid("unknown field %q", name).WithField(name)
		}
		if dst == nil {
			return nil, invalid("duplicate field %q", name).WithField(name)
		}
		if str, ok := dst.(*string); ok {
			// Decode into a string would silently accept null as the zero value.
			token, _ := dec.Token()
			value, ok := token.(string)
			if !ok {
				return nil, invalid("field %q must be a string", name).WithField(name)
			}
			*str = value
		} else if err := dec.Decode(dst); err != nil {
			return nil, invalid("invalid field %q: %v", name, err).WithField(name)
		}
		fields[name] = nil
	}
	if req.JSONRPC != "2.0" {
		return nil, invalid(`"jsonrpc" must be "2.0"`).WithField("jsonrpc")
	}
	if req.Method == "" {
		return nil, invalid(`"method" is missing`).WithField("method")
	}
	if id := bytes.TrimSpace(req.ID); len(id) > 0 && id[0] != '"' && id[0] != '-' && (id[0] < '0' || id[0] > '9') && !bytes.Equal(id, null) {
		return nil, invalid(`"id" must be a string, a number or null`).WithField("id")
	}
	return &req, nil
}

// check returns the stable discovery reason and corresponding dispatch
// error. Check access first so a peer gets refused even on the wrong transport.
func (r *Registry) check(ctx context.Context, m *Method) (string, *Error) {
	conn := r.connection(ctx)
	switch {
	case m.LocalOnly && !conn.Local:
		return "local_only", Errorf(CodeRefused, "%s only takes local callers on server.sock", m.Name)
	case m.WebSocketOnly && !conn.WebSocket:
		return "websocket_required", Errorf(CodeNotSupported, "%s only works over GET /ws", m.Name)
	}
	// Honor an older caller during discovery and dispatch, including new
	// read-only methods with an explicit minimum.
	revision, _ := ctx.Value(revisionKey{}).(int)
	if m.RequireRevision || revision != 0 && (ChangesState(m.Name) || MinRevision(m.Name) > APIMinRevision) {
		if err := CheckRevision(ctx, m.Name); err != nil {
			return "incompatible_revision", err
		}
	}
	if m.Capability != "" && !r.hasCapability(ctx, m.Capability) {
		return "capability_unavailable", Errorf(CodeNotSupported, "%s needs capability %q, which isn't available here", m.Name, m.Capability)
	}
	return "", nil
}

// Call runs a method in process, with the same lookup, policy checks and
// validation as Handle. It returns the marshaled result, or an error that is
// always an *Error.
func (r *Registry) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	r.mu.RLock()
	m, ok := r.methods[method]
	r.mu.RUnlock()
	if !ok {
		e := Errorf(CodeNotFound, "unknown method %q; see `atelier api list`", method)
		e.Code = rpcMethodNotFound
		return nil, e
	}
	if _, err := r.check(ctx, m); err != nil {
		return nil, err
	}

	if p := bytes.TrimSpace(params); len(p) == 0 || bytes.Equal(p, null) {
		params = json.RawMessage("{}")
	}
	if err := m.Params.validate(params); err != nil {
		return nil, describeHint(err, method)
	}
	result, err := m.run(ctx, params)
	if err != nil {
		e := AsError(err)
		if e.Data.Code == CodeBadRequest {
			e = describeHint(e, method)
		}
		return nil, e
	}
	data, merr := json.Marshal(result)
	if merr != nil {
		return nil, Errorf(CodeInternal, "encoding the result: %v", merr)
	}
	return data, nil
}

// run calls the handler, turning a panic into an internal error so one bad
// method can't take the server down.
func (m *Method) run(ctx context.Context, params json.RawMessage) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = Errorf(CodeInternal, "%s panicked: %v", m.Name, p)
		}
	}()
	return m.Handler(ctx, params)
}

// describeHint points a bad_request at the method's description, so an agent
// can correct the call in one turn. An error that already points at one,
// such as a peer's that host.call passes through, is left as is.
func describeHint(e *Error, method string) *Error {
	if strings.Contains(e.Message, "; see `atelier api describe ") {
		return e
	}
	hint := fmt.Sprintf("; see `atelier api describe %s`", method)
	c := *e
	c.Message += hint
	return &c
}

// decodeStrict decodes one JSON value into v, rejecting unknown fields,
// mismatched types and trailing data with bad_request errors that name the
// field.
func decodeStrict(data []byte, v any) *Error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			typ := jsonType(typeErr.Type)
			return Errorf(CodeBadRequest, "field %q must be %s %s, not %s", typeErr.Field, article(typ), typ, typeErr.Value).WithField(typeErr.Field)
		}
		if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			if unquoted, uerr := strconv.Unquote(name); uerr == nil {
				name = unquoted
			}
			return Errorf(CodeBadRequest, "unknown field %q", name).WithField(name)
		}
		return Errorf(CodeBadRequest, "invalid JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return NewError(CodeBadRequest, "invalid JSON: unexpected data after the value")
	}
	return nil
}

// jsonType names the JSON Schema type a Go type decodes from, for messages
// such as an overflowing integer's.
func jsonType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	case reflect.String:
		return "string"
	case reflect.Slice, reflect.Array:
		return "array"
	}
	return "object"
}
