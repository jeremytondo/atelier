package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// capabilities is a live capability set tests can change between calls.
type capabilities struct {
	mu  sync.Mutex
	set map[string]bool
}

func (c *capabilities) has(_ context.Context, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.set[name]
}

func (c *capabilities) toggle(name string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set[name] = on
}

type updateParams struct {
	Reboot bool   `json:"reboot,omitempty" doc:"Reboot into the new image once it's staged."`
	Image  string `json:"image,omitempty"`
}

type jobStarted struct {
	JobID string `json:"job_id"`
	State string `json:"state"`
}

type echoFilter struct {
	Topics []string `json:"topics"`
}

type echoParams struct {
	Message string      `json:"message"`
	Count   int         `json:"count,omitempty"`
	Filter  *echoFilter `json:"filter,omitempty"`
}

type failParams struct {
	Code string `json:"code"`
}

// newTestRegistry registers os.update, gated on the "os" capability, which
// starts off live, plus test.echo and test.fail, which are always available.
func newTestRegistry(t *testing.T) (*Registry, *capabilities) {
	t.Helper()
	caps := &capabilities{set: map[string]bool{"os": true}}
	r := New(caps.has)
	Register(r, Spec{
		Name:       "os.update",
		Summary:    "Stage an OS update.",
		Notes:      []string{"Defaults to reboot: false."},
		Examples:   []Example{{Title: "Stage without rebooting", Params: updateParams{}, Result: jobStarted{JobID: "job_1", State: "running"}}},
		Safety:     Mutating,
		Capability: "os",
	}, func(_ context.Context, p updateParams) (jobStarted, error) {
		return jobStarted{JobID: "job_1", State: "running"}, nil
	})
	Register(r, Spec{
		Name:     "test.echo",
		Summary:  "Echo the message.",
		Examples: []Example{{Params: echoParams{Message: "hi"}, Result: echoParams{Message: "hi"}}},
		Safety:   ReadOnly,
	}, func(_ context.Context, p echoParams) (echoParams, error) {
		return p, nil
	})
	Register(r, Spec{
		Name:    "test.fail",
		Summary: "Fail the way it's told to.",
		Safety:  ReadOnly,
	}, func(ctx context.Context, p failParams) (struct{}, error) {
		switch p.Code {
		case "panic":
			panic("boom")
		case "deadline":
			ctx, cancel := context.WithTimeout(ctx, time.Nanosecond)
			defer cancel()
			<-ctx.Done()
			return struct{}{}, fmt.Errorf("waiting: %w", ctx.Err())
		case "canceled":
			return struct{}{}, fmt.Errorf("waiting: %w", context.Canceled)
		case "plain":
			return struct{}{}, errors.New("disk on fire")
		case "nil":
			var e *Error
			return struct{}{}, e
		}
		return struct{}{}, fmt.Errorf("wrapped: %w", NewError(ErrorCode(p.Code), "told to fail"))
	})
	return r, caps
}

// call sends a request body and returns the response marshaled, as the wire
// would carry it.
func call(t *testing.T, r *Registry, body string) string {
	t.Helper()
	resp := r.Handle(context.Background(), []byte(body))
	if resp == nil {
		t.Fatalf("Handle(%s) = nil, want a response", body)
	}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// callError sends a request and returns its error, failing if it succeeded.
func callError(t *testing.T, r *Registry, body string) *Error {
	t.Helper()
	var resp Response
	if err := json.Unmarshal([]byte(call(t, r, body)), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error == nil {
		t.Fatalf("Handle(%s) succeeded with %s, want an error", body, resp.Result)
	}
	return resp.Error
}

// Gate (a): unknown fields fail with bad_request, naming the field.
func TestUnknownFieldsAreBadRequests(t *testing.T) {
	r, _ := newTestRegistry(t)

	// Check the complete error response, including the hint for the caller.
	got := call(t, r, `{"jsonrpc": "2.0", "id": 2, "method": "os.update", "params": {"restart": true}}`)
	want := `{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"unknown field \"restart\"; see ` + "`atelier api describe os.update`" + `","data":{"code":"bad_request","field":"restart"}}}`
	if got != want {
		t.Errorf("unknown field response:\n got %s\nwant %s", got, want)
	}

	for name, tt := range map[string]struct {
		body, field string
	}{
		"a field differing only in case": {`{"jsonrpc":"2.0","id":1,"method":"os.update","params":{"Reboot":true}}`, "Reboot"},
		"a nested field":                 {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":"hi","filter":{"topics":[],"topic":"x"}}}`, "filter.topic"},
		"a request envelope field":       {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":"hi"},"extra":1}`, "extra"},
		"a help.method field":            {`{"jsonrpc":"2.0","id":1,"method":"help.method","params":{"name":"os.update"}}`, "name"},
	} {
		t.Run(name, func(t *testing.T) {
			e := callError(t, r, tt.body)
			if e.Data.Code != CodeBadRequest || e.Data.Field != tt.field {
				t.Errorf("error data = %+v, want bad_request on %q", e.Data, tt.field)
			}
			if !strings.Contains(e.Message, fmt.Sprintf("unknown field %q", tt.field)) {
				t.Errorf("message = %q, want it to name the field", e.Message)
			}
		})
	}
}

// Gate (a), for a method added without Go types: its schema alone rejects
// unknown fields.
func TestUnknownFieldsAreBadRequestsForRawMethods(t *testing.T) {
	r, _ := newTestRegistry(t)
	var got json.RawMessage
	err := r.Add(Method{
		Spec: Spec{Name: "mac.notify", Summary: "Notify.", Safety: Mutating},
		Params: SchemaFor[struct {
			Title string `json:"title"`
		}](),
		Result: &Schema{},
		Handler: func(_ context.Context, params json.RawMessage) (any, error) {
			got = params
			return map[string]bool{"delivered": true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	e := callError(t, r, `{"jsonrpc":"2.0","id":1,"method":"mac.notify","params":{"title":"x","subtitle":"y"}}`)
	if e.Code != -32602 || e.Data.Code != CodeBadRequest || e.Data.Field != "subtitle" {
		t.Errorf("error = %+v, want -32602 bad_request on subtitle", e)
	}
	if got != nil {
		t.Errorf("handler ran with %s; it mustn't see rejected params", got)
	}

	resp := call(t, r, `{"jsonrpc":"2.0","id":"a","method":"mac.notify","params":{"title":"x"}}`)
	if want := `{"jsonrpc":"2.0","id":"a","result":{"delivered":true}}`; resp != want {
		t.Errorf("response = %s, want %s", resp, want)
	}
}

func TestConnectionPolicyPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		conn   *Connection
		reason string
		code   ErrorCode
	}{
		{"no connection", nil, "local_only", CodeRefused},
		{"peer WebSocket", &Connection{WebSocket: true}, "local_only", CodeRefused},
		{"local POST", &Connection{Local: true}, "websocket_required", CodeNotSupported},
		{"local WebSocket", &Connection{Local: true, WebSocket: true}, "capability_unavailable", CodeNotSupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connection func(context.Context) Connection
			if tc.conn != nil {
				connection = func(context.Context) Connection { return *tc.conn }
			}
			probes := 0
			r := NewWithConnection(func(context.Context, string) bool {
				probes++
				return false
			}, connection)
			const name = "test.restricted"
			Register(r, Spec{Name: name, Summary: "Restricted.", Safety: Mutating,
				LocalOnly: true, WebSocketOnly: true, Capability: "test"},
				func(context.Context, struct{}) (bool, error) {
					t.Fatal("denied call reached handler")
					return false, nil
				})
			ref := r.StaticCatalog()
			if probes != 0 || !slices.ContainsFunc(ref.Methods, func(m MethodDefinition) bool {
				return m.Name == name && m.Access == "local_only" && slices.Equal(m.Transports, []string{"websocket"}) && m.Capability == "test" && m.Safety == Mutating
			}) {
				t.Fatal("static catalog must publish requirements without probing capabilities")
			}
			doc, ok := r.Describe(t.Context(), name)
			if !ok || doc.Available || doc.UnavailableReason != tc.reason {
				t.Errorf("discovery = %+v, want %s", doc, tc.reason)
			}
			_, err := r.Call(t.Context(), name, json.RawMessage(`{"unknown":true}`))
			if err == nil || AsError(err).Data.Code != tc.code {
				t.Errorf("dispatch = %v, want %s before parameter validation", err, tc.code)
			}
			if tc.reason != "capability_unavailable" && probes != 0 {
				t.Error("probed capability before access or transport check")
			}
		})
	}
}

// Gate (b): a method whose capability isn't live fails with not_supported,
// checked against the live set on every call.
func TestUnmetCapabilityIsNotSupported(t *testing.T) {
	r, caps := newTestRegistry(t)
	const body = `{"jsonrpc":"2.0","id":3,"method":"os.update","params":{}}`

	caps.toggle("os", false)
	e := callError(t, r, body)
	if e.Code != -32005 || e.Data.Code != CodeNotSupported {
		t.Errorf("error = %+v, want -32005 not_supported", e)
	}
	if !strings.Contains(e.Message, `"os"`) {
		t.Errorf("message = %q, want it to name the capability", e.Message)
	}
	// Capability is checked before params, so the agent learns the method
	// can't work here before fixing its params.
	if e := callError(t, r, `{"jsonrpc":"2.0","id":3,"method":"os.update","params":{"restart":true}}`); e.Data.Code != CodeNotSupported {
		t.Errorf("unsupported call with bad params: data.code = %q, want not_supported", e.Data.Code)
	}
	doc, _ := r.Describe(context.Background(), "os.update")
	if doc.Available {
		t.Error("help shows os.update available while its capability is off")
	}

	caps.toggle("os", true)
	if got, want := call(t, r, body), `{"jsonrpc":"2.0","id":3,"result":{"job_id":"job_1","state":"running"}}`; got != want {
		t.Errorf("once the capability is live: %s, want %s", got, want)
	}
	doc, _ = r.Describe(context.Background(), "os.update")
	if !doc.Available {
		t.Error("help shows os.update unavailable while its capability is on")
	}
}

func TestCapabilityCheckSeesTheCallContext(t *testing.T) {
	type listenerKey struct{}
	r := New(func(ctx context.Context, name string) bool {
		return name == "events" && ctx.Value(listenerKey{}) == "ws"
	})
	Register(r, Spec{Name: "events.subscribe", Summary: "Subscribe.", Safety: ReadOnly, Capability: "events"},
		func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil })

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"events.subscribe"}`)
	if resp := r.Handle(context.Background(), body); resp.Error == nil || resp.Error.Data.Code != CodeNotSupported {
		t.Errorf("over POST: %+v, want not_supported", resp)
	}
	ctx := context.WithValue(context.Background(), listenerKey{}, "ws")
	if resp := r.Handle(ctx, body); resp.Error != nil {
		t.Errorf("over /ws: %+v, want success", resp.Error)
	}
}

func TestHelpIsAlwaysAvailable(t *testing.T) {
	r := New(nil)
	for _, method := range []string{"help.all", "help.method"} {
		resp := r.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"help.method","params":{"method":"`+method+`"}}`))
		if resp.Error != nil {
			t.Fatalf("help.method %s: %+v", method, resp.Error)
		}
		var doc MethodDoc
		if err := json.Unmarshal(resp.Result, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Safety != ReadOnly || doc.Capability != "" || !doc.Available {
			t.Errorf("%s: safety %q, capability %q, available %v; want read_only, always available", method, doc.Safety, doc.Capability, doc.Available)
		}
	}
}

// Gate (c): help.all and /llms.txt list exactly the registered methods, with
// schemas, examples, notes and safety tags, as methods come and go.
func TestHelpAndLLMsTxtStayInSync(t *testing.T) {
	r, _ := newTestRegistry(t)
	ctx := context.Background()

	check := func(t *testing.T, want []string) {
		t.Helper()
		resp := r.Handle(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"help.all"}`))
		if resp.Error != nil {
			t.Fatalf("help.all: %+v", resp.Error)
		}
		var catalog Catalog
		if err := json.Unmarshal(resp.Result, &catalog); err != nil {
			t.Fatal(err)
		}

		var names []string
		for _, m := range catalog.Methods {
			names = append(names, m.Name)
		}
		if diff := cmp.Diff(want, names); diff != "" {
			t.Errorf("help.all methods (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(r.Catalog(ctx), catalog); diff != "" {
			t.Errorf("help.all differs from the registry's catalog (-registry +help.all):\n%s", diff)
		}
		// /llms.txt is rendered from the same catalog, so rendering what
		// help.all returned must reproduce it exactly.
		llms := r.Markdown(ctx)
		if got := RenderMarkdown(catalog); got != llms {
			t.Errorf("/llms.txt differs from a rendering of help.all:\n%s", cmp.Diff(llms, got))
		}

		for _, m := range catalog.Methods {
			if m.Safety != ReadOnly && m.Safety != Mutating {
				t.Errorf("%s: safety = %q", m.Name, m.Safety)
			}
			if m.Params == nil || m.Params.Type != "object" || m.Params.AdditionalProperties != false || m.Result == nil {
				t.Errorf("%s: params schema %+v, result schema %+v; want a closed object and a result", m.Name, m.Params, m.Result)
			}
			doc, ok := r.Describe(ctx, m.Name)
			if !ok {
				t.Errorf("%s is in help.all but not registered", m.Name)
			}
			if diff := cmp.Diff(doc, m); diff != "" {
				t.Errorf("%s: help.method and help.all differ (-help.method +help.all):\n%s", m.Name, diff)
			}

			section := llmsSection(llms, m.Name)
			if section == "" {
				t.Errorf("/llms.txt has no section for %s", m.Name)
				continue
			}
			for _, want := range []string{"Safety: `" + string(m.Safety) + "`", "Params schema:", indent(m.Params), "Result schema:", indent(m.Result)} {
				if !strings.Contains(section, want) {
					t.Errorf("/llms.txt %s section lacks %q", m.Name, want)
				}
			}
			for _, note := range m.Notes {
				if !strings.Contains(section, "- "+note) {
					t.Errorf("/llms.txt %s section lacks note %q", m.Name, note)
				}
			}
			for _, ex := range m.Examples {
				if !strings.Contains(section, string(ex.Params)) || !strings.Contains(section, string(ex.Result)) {
					t.Errorf("/llms.txt %s section lacks example %+v", m.Name, ex)
				}
			}
		}
		for _, n := range names {
			if !strings.Contains(llms, "- [`"+n+"`]") {
				t.Errorf("/llms.txt index lacks %s", n)
			}
		}
	}

	check(t, []string{"help.all", "help.method", "os.update", "test.echo", "test.fail"})

	// The catalog has what an agent needs for the methods registered here.
	update, _ := r.Describe(ctx, "os.update")
	if update.Safety != Mutating || update.Capability != "os" || len(update.Notes) == 0 || len(update.Examples) == 0 {
		t.Errorf("os.update is described as %+v", update)
	}
	if d := update.Params.Properties["reboot"]; d == nil || d.Type != "boolean" || d.Description == "" {
		t.Errorf("os.update reboot param = %+v, want a described boolean", d)
	}

	Register(r, Spec{Name: "tools.status", Summary: "Show outdated tools.", Notes: []string{"Read-only."}, Safety: ReadOnly, Capability: "mise"},
		func(context.Context, struct{}) ([]string, error) { return nil, nil })
	check(t, []string{"help.all", "help.method", "os.update", "test.echo", "test.fail", "tools.status"})

	if !r.Remove("os.update") {
		t.Fatal("Remove(os.update) = false")
	}
	check(t, []string{"help.all", "help.method", "test.echo", "test.fail", "tools.status"})
	if e := callError(t, r, `{"jsonrpc":"2.0","id":1,"method":"os.update"}`); e.Data.Code != CodeNotFound {
		t.Errorf("removed method: data.code = %q, want not_found", e.Data.Code)
	}
}

// llmsSection returns the /llms.txt section for one method.
func llmsSection(llms, name string) string {
	_, rest, ok := strings.Cut(llms, "\n### "+name+"\n")
	if !ok {
		return ""
	}
	section, _, _ := strings.Cut(rest, "\n### ")
	return section
}

func TestCatalogIsDeterministic(t *testing.T) {
	r, _ := newTestRegistry(t)
	ctx := context.Background()
	first := r.Markdown(ctx)
	firstJSON := call(t, r, `{"jsonrpc":"2.0","id":1,"method":"help.all"}`)
	for range 20 {
		if r.Markdown(ctx) != first {
			t.Fatal("/llms.txt changed between renders")
		}
		if call(t, r, `{"jsonrpc":"2.0","id":1,"method":"help.all"}`) != firstJSON {
			t.Fatal("help.all changed between calls")
		}
	}
}

// Every key in help.all's output is snake_case, apart from JSON Schema's own
// additionalProperties and oneOf keywords.
func TestHelpOutputIsSnakeCase(t *testing.T) {
	r, _ := newTestRegistry(t)
	resp := r.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"help.all"}`))
	var v any
	if err := json.Unmarshal(resp.Result, &v); err != nil {
		t.Fatal(err)
	}
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				if k != "additionalProperties" && k != "oneOf" && !snakeCase.MatchString(k) {
					t.Errorf("key %q at %s isn't snake_case", k, path)
				}
				walk(child, path+"."+k)
			}
		case []any:
			for i, child := range v {
				walk(child, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	walk(v, "result")
}

func TestSchemaRejectsNamesThatArentSnakeCase(t *testing.T) {
	for name, f := range map[string]func(){
		"camelCase tag": func() {
			SchemaFor[struct {
				JobID string `json:"jobId"`
			}]()
		},
		"untagged field": func() {
			SchemaFor[struct{ JobID string }]()
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "snake_case") {
					t.Errorf("recovered %v, want a snake_case panic", p)
				}
			}()
			f()
		})
	}
}

func TestSchemaFor(t *testing.T) {
	type Base struct {
		HostID string `json:"host_id"`
	}
	type status struct {
		Base
		StartedAt time.Time         `json:"started_at"`
		Tags      []string          `json:"tags,omitempty" doc:"Free-form labels."`
		Labels    map[string]int    `json:"labels,omitzero"`
		Extra     json.RawMessage   `json:"extra,omitempty"`
		Peer      *struct{ X bool } `json:"-"`
		Ratio     float64           `json:"ratio"`
		hidden    int
	}
	got, err := json.Marshal(SchemaFor[status]())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"object","properties":{` +
		`"extra":{},` +
		`"host_id":{"type":"string"},` +
		`"labels":{"type":"object","additionalProperties":{"type":"integer"}},` +
		`"ratio":{"type":"number"},` +
		`"started_at":{"type":"string","format":"date-time"},` +
		`"tags":{"type":"array","description":"Free-form labels.","items":{"type":"string"}}},` +
		`"required":["host_id","started_at","ratio"],"additionalProperties":false}`
	if string(got) != want {
		t.Errorf("SchemaFor:\n got %s\nwant %s", got, want)
	}
	_ = status{}.hidden
}

func TestErrors(t *testing.T) {
	r, _ := newTestRegistry(t)
	for name, tt := range map[string]struct {
		body    string
		rpcCode int
		code    ErrorCode
		field   string
		message string
	}{
		"invalid JSON":            {`{"jsonrpc":`, -32700, CodeBadRequest, "", "parse error"},
		"a batch":                 {`[{"jsonrpc":"2.0","id":1,"method":"help.all"}]`, -32600, CodeBadRequest, "", "batch"},
		"a non-object request":    {`"help.all"`, -32600, CodeBadRequest, "", "JSON object"},
		"the wrong version":       {`{"jsonrpc":"1.0","id":1,"method":"help.all"}`, -32600, CodeBadRequest, "jsonrpc", "2.0"},
		"no method":               {`{"jsonrpc":"2.0","id":1}`, -32600, CodeBadRequest, "method", "missing"},
		"an object id":            {`{"jsonrpc":"2.0","id":{},"method":"help.all"}`, -32600, CodeBadRequest, "id", "id"},
		"an unknown method":       {`{"jsonrpc":"2.0","id":1,"method":"os.upgrade"}`, -32601, CodeNotFound, "", `unknown method "os.upgrade"`},
		"array params":            {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":["hi"]}`, -32602, CodeBadRequest, "", "params must be an object"},
		"a missing field":         {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{}}`, -32602, CodeBadRequest, "message", `missing required field "message"`},
		"a null required field":   {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":null}}`, -32602, CodeBadRequest, "message", `field "message" must be a string, not null`},
		"a wrong type":            {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":1}}`, -32602, CodeBadRequest, "message", `field "message" must be a string`},
		"a fraction for an int":   {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":"x","count":1.5}}`, -32602, CodeBadRequest, "count", "integer"},
		"a wrong nested type":     {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":"x","filter":{"topics":["a",2]}}}`, -32602, CodeBadRequest, "filter.topics[1]", "string"},
		"an int overflow":         {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":"x","count":99999999999999999999999}}`, -32602, CodeBadRequest, "count", "must be an integer, not number 99999999999999999999999; see `atelier api describe test.echo`"},
		"help for an unknown":     {`{"jsonrpc":"2.0","id":1,"method":"help.method","params":{"method":"nope.nope"}}`, -32004, CodeNotFound, "method", `unknown method "nope.nope"`},
		"refused":                 {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"refused"}}`, -32001, CodeRefused, "", "told to fail"},
		"timeout":                 {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"timeout"}}`, -32002, CodeTimeout, "", "told to fail"},
		"unavailable":             {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"unavailable"}}`, -32003, CodeUnavailable, "", "told to fail"},
		"not_supported":           {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"not_supported"}}`, -32005, CodeNotSupported, "", "told to fail"},
		"a context deadline":      {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"deadline"}}`, -32002, CodeTimeout, "", "deadline exceeded"},
		"a canceled context":      {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"canceled"}}`, -32003, CodeUnavailable, "", "canceled"},
		"a plain error":           {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"plain"}}`, -32603, CodeInternal, "", "disk on fire"},
		"a typed nil error":       {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"nil"}}`, -32603, CodeInternal, "", "nil *rpc.Error"},
		"duplicate id":            {`{"jsonrpc":"2.0","id":1,"id":2,"method":"help.all"}`, -32600, CodeBadRequest, "id", `duplicate field "id"`},
		"duplicate method":        {`{"jsonrpc":"2.0","id":1,"method":"help.all","method":"os.update"}`, -32600, CodeBadRequest, "method", `duplicate field "method"`},
		"duplicate jsonrpc":       {`{"jsonrpc":"1.0","jsonrpc":"2.0","id":1,"method":"help.all"}`, -32600, CodeBadRequest, "jsonrpc", `duplicate field "jsonrpc"`},
		"null method":             {`{"jsonrpc":"2.0","id":1,"method":null}`, -32600, CodeBadRequest, "method", `field "method" must be a string`},
		"null jsonrpc":            {`{"jsonrpc":null,"id":1,"method":"help.all"}`, -32600, CodeBadRequest, "jsonrpc", `field "jsonrpc" must be a string`},
		"nonstring method":        {`{"jsonrpc":"2.0","id":1,"method":{}}`, -32600, CodeBadRequest, "method", `field "method" must be a string`},
		"nonstring jsonrpc":       {`{"jsonrpc":2,"id":1,"method":"help.all"}`, -32600, CodeBadRequest, "jsonrpc", `field "jsonrpc" must be a string`},
		"duplicate params":        {`{"jsonrpc":"2.0","id":1,"method":"os.update","params":{},"p\u0061rams":{}}`, -32600, CodeBadRequest, "params", `duplicate field "params"`},
		"a miscased envelope key": {`{"JSONRPC":"2.0","jsonrpc":"2.0","id":1,"method":"help.all"}`, -32600, CodeBadRequest, "JSONRPC", `unknown field "JSONRPC"`},
		"a miscased method key":   {`{"jsonrpc":"2.0","id":1,"Method":"help.all"}`, -32600, CodeBadRequest, "Method", `unknown field "Method"`},
		"a null array item":       {`{"jsonrpc":"2.0","id":1,"method":"test.echo","params":{"message":"x","filter":{"topics":["a",null]}}}`, -32602, CodeBadRequest, "filter.topics[1]", "must be a string, not null"},
		"a panic":                 {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"panic"}}`, -32603, CodeInternal, "", "boom"},
		"a handler's bad_request": {`{"jsonrpc":"2.0","id":1,"method":"test.fail","params":{"code":"bad_request"}}`, -32602, CodeBadRequest, "", "told to fail; see `atelier api describe test.fail`"},
	} {
		t.Run(name, func(t *testing.T) {
			e := callError(t, r, tt.body)
			if e.Code != tt.rpcCode || e.Data.Code != tt.code || e.Data.Field != tt.field {
				t.Errorf("error = %d %+v, want %d {Code:%s Field:%s}", e.Code, e.Data, tt.rpcCode, tt.code, tt.field)
			}
			if !strings.Contains(e.Message, tt.message) {
				t.Errorf("message = %q, want it to contain %q", e.Message, tt.message)
			}
		})
	}
}

// A long key can fill the path buffer exactly. Visiting siblings should
// reuse any growth instead of copying that prefix once per array element.
func BenchmarkWideParams(b *testing.B) {
	s := &Schema{Type: "object"}
	for _, width := range []int{1, 64} {
		b.Run(fmt.Sprintf("items=%d", width), func(b *testing.B) {
			data := []byte(`{"` + strings.Repeat("k", 1024) + `":[` + strings.Repeat("0,", width-1) + `0]}`)
			b.ReportAllocs()
			for b.Loop() {
				if err := s.validate(data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestErrorShapeOnTheWire(t *testing.T) {
	r, _ := newTestRegistry(t)
	got := call(t, r, `not json`)
	want := `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error: the request isn't valid JSON","data":{"code":"bad_request"}}}`
	if got != want {
		t.Errorf("parse error:\n got %s\nwant %s", got, want)
	}
	got = call(t, r, `{"jsonrpc":"2.0","id":"x","method":"os.upgrade"}`)
	want = `{"jsonrpc":"2.0","id":"x","error":{"code":-32601,"message":"unknown method \"os.upgrade\"; see ` + "`atelier api list`" + `","data":{"code":"not_found"}}}`
	if got != want {
		t.Errorf("unknown method:\n got %s\nwant %s", got, want)
	}
}

func TestNotificationsGetNoResponse(t *testing.T) {
	r, _ := newTestRegistry(t)
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"test.echo","params":{"message":"hi"}}`,
		`{"jsonrpc":"2.0","method":"os.upgrade"}`,
	} {
		if resp := r.Handle(context.Background(), []byte(body)); resp != nil {
			t.Errorf("Handle(%s) = %+v, want nil", body, resp)
		}
	}
}

func TestParamsMayBeOmitted(t *testing.T) {
	r, _ := newTestRegistry(t)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"os.update"}`,
		`{"jsonrpc":"2.0","id":1,"method":"os.update","params":null}`,
	} {
		if e := r.Handle(context.Background(), []byte(body)).Error; e != nil {
			t.Errorf("Handle(%s): %+v", body, e)
		}
	}
}

func TestResultExampleChoiceTreatsNullAsAbsent(t *testing.T) {
	result, err := ParseSchema([]byte(`{
		"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},
		"oneOf":[{"required":["a"]},{"required":["b"]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	m := Method{
		Spec:   Spec{Name: "test.choice", Summary: "Choose a or b.", Safety: ReadOnly},
		Params: SchemaFor[struct{}](), Result: result,
		Handler: func(context.Context, json.RawMessage) (any, error) { return nil, nil },
	}
	m.Examples = []Example{{Result: json.RawMessage(`{"a":null}`)}}
	if err := New(nil).Add(m); err == nil || !strings.Contains(err.Error(), "exactly one of a, b") {
		t.Errorf("registering a null choice: got %v, want a missing choice", err)
	}
	m.Examples = []Example{{Result: json.RawMessage(`{"a":null,"b":"chosen"}`)}}
	if err := New(nil).Add(m); err != nil {
		t.Errorf("a null optional field should leave b as the only choice: %v", err)
	}
}

func TestInvalidMethodsAreRefused(t *testing.T) {
	ok := func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil }
	for name, tt := range map[string]struct {
		spec Spec
		want string
	}{
		"a duplicate":          {Spec{Name: "help.all", Summary: "x", Safety: ReadOnly}, "already registered"},
		"no namespace":         {Spec{Name: "status", Summary: "x", Safety: ReadOnly}, "namespace.method"},
		"a camelCase name":     {Spec{Name: "server.whoAmI", Summary: "x", Safety: ReadOnly}, "namespace.method"},
		"no safety tag":        {Spec{Name: "server.ping", Summary: "x"}, "safety"},
		"no summary":           {Spec{Name: "server.ping", Safety: ReadOnly}, "summary"},
		"a stale example":      {Spec{Name: "server.ping", Summary: "x", Safety: ReadOnly, Examples: []Example{{Params: map[string]any{"verbose": true}}}}, `unknown field "verbose"`},
		"a stale result":       {Spec{Name: "server.ping", Summary: "x", Safety: ReadOnly, Examples: []Example{{Result: map[string]any{"pong": true}}}}, `unknown field "pong"`},
		"a non-object example": {Spec{Name: "server.ping", Summary: "x", Safety: ReadOnly, Examples: []Example{{Params: []int{1}}}}, "must be an object"},
	} {
		t.Run(name, func(t *testing.T) {
			r := New(nil)
			defer func() {
				if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), tt.want) {
					t.Errorf("recovered %v, want a panic about %q", p, tt.want)
				}
			}()
			Register(r, tt.spec, ok)
		})
	}

	r := New(nil)
	if err := r.Add(Method{Spec: Spec{Name: "x.y", Summary: "x", Safety: ReadOnly}, Params: &Schema{Type: "array"}, Result: &Schema{}, Handler: func(context.Context, json.RawMessage) (any, error) { return nil, nil }}); err == nil {
		t.Error("Add accepted non-object params")
	}
	for name, register := range map[string]func(){
		"string params": func() {
			Register(r, Spec{Name: "x.z", Summary: "x", Safety: ReadOnly}, func(context.Context, string) (struct{}, error) { return struct{}{}, nil })
		},
		"map params": func() {
			Register(r, Spec{Name: "x.z", Summary: "x", Safety: ReadOnly}, func(context.Context, map[string]any) (struct{}, error) { return struct{}{}, nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "must be a struct") {
					t.Errorf("recovered %v, want a panic about non-struct params", p)
				}
			}()
			register()
		})
	}
}

type registryExample struct {
	reg   *Registry
	names []string
}

func (e *registryExample) MarshalJSON() ([]byte, error) {
	e.names = e.reg.Names()
	return json.Marshal(e.names)
}

func TestAddBatchIsAtomic(t *testing.T) {
	r := New(nil)
	before := r.Names()
	first := Method{
		Spec:    Spec{Name: "pad.list", Summary: "List.", Safety: ReadOnly},
		Params:  &Schema{Type: "object"},
		Result:  &Schema{Type: "object"},
		Handler: func(context.Context, json.RawMessage) (any, error) { return struct{}{}, nil },
	}
	reject := func(second Method) {
		t.Helper()
		if i, err := r.AddBatch([]Method{first, second}); err == nil || i != 1 {
			t.Fatalf("adding %q second: got (%d, %v), want error at index 1", second.Name, i, err)
		}
		if got := r.Names(); !slices.Equal(got, before) {
			t.Fatalf("after rejecting %q: got %v, want %v", second.Name, got, before)
		}
	}

	// Observe discovery during preparation. The array fails the object schema.
	ex := &registryExample{reg: r}
	bad := first
	bad.Name = "pad.read"
	bad.Examples = []Example{{Result: ex}}
	reject(bad)
	if !slices.Equal(ex.names, before) {
		t.Fatalf("during preparation: got %v, want %v", ex.names, before)
	}

	reject(first) // Duplicate within the batch.
	taken := first
	taken.Name = "help.all"
	reject(taken)
}

func TestConcurrentCallsAndRegistration(t *testing.T) {
	r, caps := newTestRegistry(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			name := fmt.Sprintf("dyn.m%d", i)
			Register(r, Spec{Name: name, Summary: "x", Safety: ReadOnly}, func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil })
			for range 20 {
				r.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"help.all"}`))
				r.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"os.update"}`))
				caps.toggle("os", i%2 == 0)
				_ = r.Markdown(context.Background())
			}
			r.Remove(name)
		})
	}
	wg.Wait()
	var names []string
	for _, m := range r.Catalog(context.Background()).Methods {
		names = append(names, m.Name)
	}
	if slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "dyn.") }) {
		t.Errorf("dynamic methods left behind: %v", names)
	}
}

func TestNativeResultNulls(t *testing.T) {
	type result struct {
		N int `json:"n,omitempty"`
	}
	r := New(nil)
	// A native example may still use null for an omitted optional field.
	Register(r, Spec{
		Name: "test.native", Summary: "Native method.", Safety: ReadOnly,
		Examples: []Example{{Result: json.RawMessage(`{"n":null}`)}},
	}, func(context.Context, struct{}) (*result, error) { return nil, nil })

	// Live result validation applies only to provider replies.
	if got, err := r.Call(t.Context(), "test.native", nil); err != nil || string(got) != "null" {
		t.Fatalf("test.native = %s, %v, want null", got, err)
	}
}

// Typed arrays and maps reject null items and values unless they're Go
// pointers. An optional property still has to match its type when present.
func TestNulls(t *testing.T) {
	type item struct {
		N int `json:"n"`
	}
	type params struct {
		Items    []item           `json:"items,omitempty"`
		Ptrs     []*item          `json:"ptrs,omitempty"`
		Counts   map[string]int   `json:"counts,omitempty"`
		Anything []any            `json:"anything,omitempty"`
		Opt      *item            `json:"opt,omitempty"`
		Values   map[string]*bool `json:"values,omitempty"`
	}
	s := SchemaFor[params]()
	for body, field := range map[string]string{
		`{"items":[null]}`:      "items[0]",
		`{"counts":{"k":null}}`: "counts.k",
		`{"items":null}`:        "items",
		`{"ptrs":[null]}`:       "",
		`{"anything":[null]}`:   "",
		`{"opt":null}`:          "opt",
		`{"values":{"k":null}}`: "",
	} {
		err := s.validate([]byte(body))
		switch {
		case field == "" && err != nil:
			t.Errorf("validate(%s) = %v, want it accepted", body, err)
		case field != "" && (err == nil || err.Data.Field != field || !strings.Contains(err.Message, "not null")):
			t.Errorf("validate(%s) = %v, want a null rejected at %s", body, err, field)
		}
	}
}

// Types encoding/json writes as strings or numbers get schemas that say so,
// and values that pass the schema decode.
func TestSchemaMatchesEncodingJSON(t *testing.T) {
	type blob []byte
	type params struct {
		Addr  netip.Addr  `json:"addr"`
		Bytes []byte      `json:"bytes"`
		Blob  blob        `json:"blob"`
		Num   json.Number `json:"num"`
	}
	s := SchemaFor[params]()
	for name, want := range map[string]Schema{
		"addr":  {Type: "string"},
		"bytes": {Type: "string", Format: "byte"},
		"blob":  {Type: "string", Format: "byte"},
		"num":   {Type: "number"},
	} {
		if diff := cmp.Diff(want, *s.Properties[name]); diff != "" {
			t.Errorf("%s schema (-want +got):\n%s", name, diff)
		}
	}

	in := params{Addr: netip.MustParseAddr("100.64.0.1"), Bytes: []byte("hi"), Blob: blob{0, 255}, Num: "1.5"}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.validate(data); err != nil {
		t.Fatalf("validate(%s): %v", data, err)
	}
	var out params
	if err := decodeStrict(data, &out); err != nil {
		t.Fatalf("decodeStrict(%s): %v", data, err)
	}
	if diff := cmp.Diff(in, out, cmp.Comparer(func(a, b netip.Addr) bool { return a == b })); diff != "" {
		t.Errorf("round trip (-in +out):\n%s", diff)
	}
}

func TestSchemaRejectsEmbeddedPointersAndRecursion(t *testing.T) {
	type Base struct {
		ID string `json:"id"`
	}
	type node struct {
		Kids []node `json:"kids"`
	}
	for name, tt := range map[string]struct {
		f    func()
		want string
	}{
		"an embedded pointer": {func() {
			SchemaFor[struct {
				*Base
			}]()
		}, "embeds pointer"},
		"a recursive type": {func() { SchemaFor[node]() }, "recursive type"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), tt.want) {
					t.Errorf("recovered %v, want a panic about %q", p, tt.want)
				}
			}()
			tt.f()
		})
	}
	// A named embedded pointer is an ordinary field.
	if s := SchemaFor[struct {
		*Base `json:"base,omitempty"`
	}](); s.Properties["base"] == nil {
		t.Errorf("named embedded pointer: %+v, want a base property", s)
	}
}

func TestDateTimesAreChecked(t *testing.T) {
	r := New(nil)
	Register(r, Spec{Name: "test.at", Summary: "x", Safety: ReadOnly},
		func(_ context.Context, p struct {
			At time.Time `json:"at"`
		}) (struct{}, error) {
			return struct{}{}, nil
		})
	e := callError(t, r, `{"jsonrpc":"2.0","id":1,"method":"test.at","params":{"at":"yesterday"}}`)
	if e.Code != -32602 || e.Data.Code != CodeBadRequest || e.Data.Field != "at" || !strings.Contains(e.Message, "RFC 3339") {
		t.Errorf("error = %+v, want bad_request on at", e)
	}
	if resp := r.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"test.at","params":{"at":"2026-12-02T10:00:00Z"}}`)); resp.Error != nil {
		t.Errorf("a valid date-time: %+v", resp.Error)
	}
}

// A raw method never sees params with data after the value.
func TestTrailingDataIsBadRequest(t *testing.T) {
	r := New(nil)
	ran := false
	if err := r.Add(Method{
		Spec:   Spec{Name: "mac.notify", Summary: "Notify.", Safety: Mutating},
		Params: &Schema{Type: "object"},
		Result: &Schema{},
		Handler: func(context.Context, json.RawMessage) (any, error) {
			ran = true
			return nil, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	_, err := r.Call(context.Background(), "mac.notify", json.RawMessage(`{"title":"x"} {"title":"y"}`))
	var e *Error
	if !errors.As(err, &e) || e.Data.Code != CodeBadRequest || !strings.Contains(e.Message, "after the value") {
		t.Errorf("Call = %v, want bad_request for trailing data", err)
	}
	if ran {
		t.Error("handler ran with trailing data")
	}
}

// A null id is a request, not a notification, and is echoed back.
func TestNullIDGetsAResponse(t *testing.T) {
	r, _ := newTestRegistry(t)
	got := call(t, r, `{"jsonrpc":"2.0","id":null,"method":"test.echo","params":{"message":"hi"}}`)
	if want := `{"jsonrpc":"2.0","id":null,"result":{"message":"hi"}}`; got != want {
		t.Errorf("response = %s, want %s", got, want)
	}
}

func TestCatalogDoesNotAlias(t *testing.T) {
	r, _ := newTestRegistry(t)
	ctx := context.Background()
	before := r.Catalog(ctx)
	scribble := r.Catalog(ctx)
	scribble.ErrorCodes[0].Meaning = "x"
	for i := range scribble.Methods {
		m := &scribble.Methods[i]
		for j := range m.Notes {
			m.Notes[j] = "x"
		}
		for j := range m.Examples {
			m.Examples[j].Title = "x"
			m.Examples[j].Params[0] = 'x'
		}
	}
	if diff := cmp.Diff(before, r.Catalog(ctx)); diff != "" {
		t.Errorf("changing a catalog changed the registry (-before +after):\n%s", diff)
	}
}

// Stable Mac packaging reads this contract from the selected core tag.
func TestSchemaKeywords(t *testing.T) {
	data, err := os.ReadFile("schema-keywords.json")
	if err != nil {
		t.Fatal(err)
	}
	var declared, keywords []string
	if err := json.Unmarshal(data, &declared); err != nil {
		t.Fatal(err)
	}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[Schema]()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		keywords = append(keywords, name)
	}
	slices.Sort(keywords)
	if diff := cmp.Diff(declared, keywords); diff != "" {
		t.Errorf("update schema-keywords.json (-declared +Schema):\n%s", diff)
	}
}

func TestParseSchema(t *testing.T) {
	s, err := ParseSchema([]byte(`{"type":"object","description":"d","properties":{"when":{"type":"string","format":"date-time"},"tags":{"type":"array","items":{"type":"string"},"nullable":true},"env":{"type":"object","additionalProperties":{"type":"string"}}},"required":["when"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.AdditionalProperties != false || s.Properties["env"].AdditionalProperties.(*Schema).Type != "string" || s.Properties["tags"].Items.Type != "string" {
		t.Errorf("ParseSchema = %+v", s)
	}
	if e := s.validate([]byte(`{"when":"2026-12-02T15:04:05Z","env":{"a":"b"}}`)); e != nil {
		t.Errorf("valid params: %v", e)
	}
	if e := s.validate([]byte(`{"when":"x"}`)); e == nil {
		t.Error("a bad date-time passed")
	}

	for _, bad := range []string{
		`[]`,
		`{"type":"thing"}`,
		`{"type":"object","minProperties":1}`,
		`{"type":"string","format":"email"}`,
		`{"type":"string","format":"byte"}`,
		`{"type":"integer","format":"date-time"}`,
		`{"type":"object","properties":{"fooBar":{}}}`,
		`{"type":"integer","enum":["x"]}`,
		`{"type":"string","enum":[]}`,
		`{"type":"string","enum":[null]}`,
		`{"type":"number","minimum":1}`,
		`{"type":"integer","minimum":1.5}`,
		`{"type":"integer","maximum":"1"}`,
		`{"type":"integer","maximum":9223372036854775808}`,
		`{"type":"integer","minimum":10,"maximum":0}`,
		`{"type":"integer","minimum":1,"minim\u0075m":0}`,
		`{"type":"object","properties":{"a":{"pattern":"x"}},"properties":{"a":{}}}`,
		`{"type":"object","oneOf":[]}`,
		`{"type":"object","properties":{"a":{}},"oneOf":[{"required":["a"]}]}`,
		`{"type":"object","properties":{"a":{}},"oneOf":[{"required":["a"]},{"required":["a"]}]}`,
		`{"type":"object","properties":{"a":{}},"oneOf":[{"required":["a"]},{"required":["b"]}]}`,
		`{"type":"object","properties":{"a":{},"b":{}},"oneOf":[{"required":["a","b"]},{"required":["b"]}]}`,
		`{"type":"object","properties":{"a":{},"b":{}},"required":["b"],"oneOf":[{"required":["a"]},{"required":["b"]}]}`,
		`{"type":"object","properties":{"a":{"type":"string","enum":["x","x"]}}}`,
		`{"type":"object","properties":{"a":{}},"required":["a","a"]}`,
		`{"type":"object","required":["a"]}`,
		`{"type":"object","additionalProperties":true}`,
		`{"type":"array","items":{"type":"nope"}}`,
		`{"type":"string","items":{}}`,
		`{"properties":{}}`,
		`{"description":1}`,
		`{"nullable":"yes"}`,
		`{} {}`,
		strings.Repeat(`{"type":"array","items":`, 40) + `{}` + strings.Repeat(`}`, 40),
	} {
		if _, err := ParseSchema([]byte(bad)); err == nil || err.Data.Code != CodeBadRequest {
			t.Errorf("ParseSchema(%s) = %v, want bad_request", bad, err)
		}
	}
}

func TestOneSidedIntegerBounds(t *testing.T) {
	const below, above = "-9223372036854775809", "9223372036854775808"
	for _, tt := range []struct{ schema, edge, allowed, rejected string }{
		{`{"type":"integer","minimum":-9223372036854775808}`, "-9223372036854775808", above, below},
		{`{"type":"integer","maximum":9223372036854775807}`, "9223372036854775807", below, above},
	} {
		s, err := ParseSchema([]byte(tt.schema))
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{tt.edge, tt.allowed} {
			if err := s.validate([]byte(value)); err != nil {
				t.Errorf("%s rejected %s: %v", tt.schema, value, err)
			}
		}
		if err := s.validate([]byte(tt.rejected)); err == nil || err.Data.Code != CodeBadRequest {
			t.Errorf("%s with %s: got %v, want bad_request", tt.schema, tt.rejected, err)
		}
	}
}

func TestUnsupportedConstraintNamesTheKeyword(t *testing.T) {
	for keyword, schema := range map[string]string{
		"pattern":   `{"type":"string","pattern":"x"}`,
		"minLength": `{"type":"object","properties":{"z":{"type":"string","pattern":"x"},"a":{"type":"string","minLength":1}}}`,
		"not":       `{"type":"object","properties":{"a":{},"b":{}},"oneOf":[{"required":["a"],"pattern":"x","not":{}},{"required":["b"]}]}`,
	} {
		if _, e := ParseSchema([]byte(schema)); e == nil || !strings.Contains(e.Message, keyword) || !strings.Contains(e.Message, "unsupported") {
			t.Errorf("ParseSchema(%s) should identify unsupported %q, got %v", schema, keyword, e)
		}
	}
}

func TestErrorCodeKnown(t *testing.T) {
	for _, doc := range errorCodes {
		if !doc.Code.Known() {
			t.Errorf("%s isn't known", doc.Code)
		}
	}
	if ErrorCode("exploded").Known() || ErrorCode("").Known() {
		t.Error("an unknown code is known")
	}
}

func TestNames(t *testing.T) {
	r := New(nil)
	if got := r.Names(); !slices.Equal(got, []string{"help.all", "help.method"}) {
		t.Errorf("Names = %v", got)
	}
}
