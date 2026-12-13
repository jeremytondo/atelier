package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Catalog is the live description of every registered method: what help.all
// returns and what Markdown renders.
type Catalog struct {
	Methods    []MethodDoc    `json:"methods" doc:"Every registered method, sorted by name."`
	ErrorCodes []ErrorCodeDoc `json:"error_codes" doc:"The string codes errors carry in error.data.code."`
}

// MethodDoc describes one method for the current connection.
type MethodDoc struct {
	MethodDefinition
	Available         bool   `json:"available" doc:"Whether this caller can dispatch over this transport now. Params and runtime permissions are checked separately."`
	UnavailableReason string `json:"unavailable_reason,omitempty" doc:"When unavailable, local_only (refused), websocket_required, incompatible_revision or capability_unavailable (not_supported)."`
}

// MethodDefinition describes requirements without evaluating a caller.
type MethodDefinition struct {
	Name        string       `json:"name"`
	Summary     string       `json:"summary"`
	Description string       `json:"description,omitempty"`
	Safety      Safety       `json:"safety" doc:"read_only, or mutating if the method changes anything."`
	Access      string       `json:"access" doc:"admitted for any admitted caller or local_only for server.sock."`
	Transports  []string     `json:"transports" doc:"Supported transports. post uses POST /rpc and websocket uses GET /ws."`
	Capability  string       `json:"capability,omitempty" doc:"The capability the method needs, if any."`
	Notes       []string     `json:"notes,omitempty"`
	Params      *Schema      `json:"params" doc:"JSON Schema of the params object. Unknown fields are rejected."`
	Result      *Schema      `json:"result" doc:"JSON Schema of the result."`
	Examples    []ExampleDoc `json:"examples,omitempty"`
}

// ExampleDoc is a sample call, already checked against the method's schemas.
type ExampleDoc struct {
	Title  string          `json:"title,omitempty"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result,omitempty"`
}

// ErrorCodeDoc describes one string error code.
type ErrorCodeDoc struct {
	Code    ErrorCode `json:"code"`
	RPCCode int       `json:"rpc_code" doc:"The JSON-RPC error.code that usually accompanies it."`
	Meaning string    `json:"meaning"`
}

// Catalog evaluates the same policy as Call for each registered method.
func (r *Registry) Catalog(ctx context.Context) Catalog {
	methods := r.sortedMethods()
	c := Catalog{Methods: make([]MethodDoc, 0, len(methods)), ErrorCodes: slices.Clone(errorCodes)}
	for _, m := range methods {
		c.Methods = append(c.Methods, r.describe(ctx, m))
	}
	return c
}

// Reference is the offline catalog used by the generated API reference.
type Reference struct {
	Methods    []MethodDefinition
	ErrorCodes []ErrorCodeDoc
}

// StaticCatalog lists requirements without probing live capabilities.
func (r *Registry) StaticCatalog() Reference {
	c := Reference{ErrorCodes: slices.Clone(errorCodes)}
	for _, m := range r.sortedMethods() {
		c.Methods = append(c.Methods, m.definition())
	}
	return c
}

func (r *Registry) sortedMethods() []*Method {
	r.mu.RLock()
	methods := make([]*Method, 0, len(r.methods))
	for _, m := range r.methods {
		methods = append(methods, m)
	}
	r.mu.RUnlock()
	sort.Slice(methods, func(i, j int) bool { return methods[i].Name < methods[j].Name })
	return methods
}

// Describe describes one method, if it's registered.
func (r *Registry) Describe(ctx context.Context, name string) (MethodDoc, bool) {
	r.mu.RLock()
	m, ok := r.methods[name]
	r.mu.RUnlock()
	if !ok {
		return MethodDoc{}, false
	}
	return r.describe(ctx, m), true
}

func (r *Registry) describe(ctx context.Context, m *Method) MethodDoc {
	reason, err := r.check(ctx, m)
	return MethodDoc{MethodDefinition: m.definition(), Available: err == nil, UnavailableReason: reason}
}

func (m *Method) definition() MethodDefinition {
	access := "admitted"
	if m.LocalOnly {
		access = "local_only"
	}
	transports := []string{"post", "websocket"}
	if m.WebSocketOnly {
		transports = transports[1:]
	}
	notes := slices.Clone(m.Notes)
	if m.RequireRevision {
		notes = append(notes, RevisionNote)
	}
	return MethodDefinition{
		Name:        m.Name,
		Summary:     m.Summary,
		Description: m.Description,
		Safety:      m.Safety,
		Capability:  m.Capability,
		Access:      access,
		Transports:  transports,
		Notes:       notes,
		Params:      m.Params,
		Result:      m.Result,
		Examples:    cloneExamples(m.examples),
	}
}

func cloneExamples(examples []ExampleDoc) []ExampleDoc {
	c := slices.Clone(examples)
	for i := range c {
		c[i].Params = slices.Clone(c[i].Params)
		c[i].Result = slices.Clone(c[i].Result)
	}
	return c
}

// HelpMethodParams are help.method's params.
type HelpMethodParams struct {
	Method string `json:"method" doc:"The method to describe, such as \"os.update\"."`
}

func registerHelp(r *Registry) {
	Register(r, Spec{
		Name:        "help.all",
		Summary:     "Describe every method this server offers.",
		Description: "Returns each method's requirements, availability, safety, JSON Schemas, examples and notes, plus the error codes.",
		Notes: []string{
			"HTTP discovery (including /api/help and /llms.txt) evaluates POST /rpc. Over GET /ws, help evaluates the current WebSocket.",
			"Availability covers dispatch only. A call can still fail a runtime check such as Mac Accessibility permission.",
		},
		Examples: []Example{{Title: "List every method", Params: struct{}{}}},
		Safety:   ReadOnly,
	}, func(ctx context.Context, _ struct{}) (Catalog, error) {
		return r.Catalog(ctx), nil
	})

	Register(r, Spec{
		Name:     "help.method",
		Summary:  "Describe one method.",
		Notes:    []string{"An unknown method fails with not_found."},
		Examples: []Example{{Title: "Describe help.all", Params: HelpMethodParams{Method: "help.all"}}},
		Safety:   ReadOnly,
	}, func(ctx context.Context, p HelpMethodParams) (MethodDoc, error) {
		doc, ok := r.Describe(ctx, p.Method)
		if !ok {
			return MethodDoc{}, Errorf(CodeNotFound, "unknown method %q; see `atelier api list`", p.Method).WithField("method")
		}
		return doc, nil
	})
}

// Markdown renders the registry's catalog for /llms.txt.
func (r *Registry) Markdown(ctx context.Context) string {
	return RenderMarkdown(r.Catalog(ctx))
}

// RenderMarkdown renders a catalog as Markdown, for /llms.txt. It's a pure
// function of the catalog, so it can't say anything help.all doesn't.
func RenderMarkdown(c Catalog) string {
	var b strings.Builder
	b.WriteString(`# Atelier API

> Atelier's JSON-RPC 2.0 API: every method registered on this server, and whether you can dispatch it over POST /rpc. Call help.all for JSON or send it over GET /ws to check that WebSocket.

## Conventions

- Requests are JSON-RPC 2.0: {"jsonrpc": "2.0", "id": 1, "method": "...", "params": {...}}. Params are always an object.
- JSON field names are snake_case. Unknown fields are rejected with bad_request, so check the params schema rather than guessing.
- Safety describes the effect (read_only or mutating). Access is admitted for any admitted caller or local_only for server.sock.
- The post transport uses POST /rpc. The websocket transport uses GET /ws.
- Dispatch can still fail a runtime check such as Mac Accessibility permission. A local_only denial returns refused. A missing capability or WebSocket returns not_supported.
- Errors carry a readable string code in error.data.code, and the offending field in error.data.field when there is one.

## Error codes

| Code | JSON-RPC code | Meaning |
| --- | --- | --- |
`)
	for _, e := range c.ErrorCodes {
		fmt.Fprintf(&b, "| `%s` | %d | %s |\n", e.Code, e.RPCCode, e.Meaning)
	}

	b.WriteString("\n## Methods\n\n")
	for _, m := range c.Methods {
		fmt.Fprintf(&b, "- [`%s`](#%s) (%s): %s\n", m.Name, anchor(m.Name), m.Safety, m.Summary)
	}

	for _, m := range c.Methods {
		b.WriteString("\n")
		writeMethod(&b, m)
	}
	return b.String()
}

// RenderMethodMarkdown renders one method as RenderMarkdown does, for
// `atelier api describe`.
func RenderMethodMarkdown(m MethodDoc) string {
	var b strings.Builder
	writeMethod(&b, m)
	return b.String()
}

func writeMethod(b *strings.Builder, m MethodDoc) {
	fmt.Fprintf(b, "### %s\n\n%s\n\n", m.Name, m.Summary)
	if m.Description != "" {
		fmt.Fprintf(b, "%s\n\n", m.Description)
	}
	fmt.Fprintf(b, "- Safety: `%s`\n", m.Safety)
	if m.Access != "" {
		fmt.Fprintf(b, "- Access: `%s`\n- Transports: %s\n", m.Access, strings.Join(m.Transports, ", "))
	}
	capability := m.Capability
	if capability == "" {
		capability = "none"
	}
	fmt.Fprintf(b, "- Capability: `%s`\n", capability)
	switch {
	case m.Access == "" && m.Available:
		b.WriteString("- Available: unknown (older server checks capabilities only)\n")
	case m.UnavailableReason != "":
		fmt.Fprintf(b, "- Available: false (`%s`)\n", m.UnavailableReason)
	default:
		fmt.Fprintf(b, "- Available: %t\n", m.Available)
	}
	if len(m.Notes) > 0 {
		b.WriteString("\nNotes:\n\n")
		for _, n := range m.Notes {
			fmt.Fprintf(b, "- %s\n", n)
		}
	}
	fmt.Fprintf(b, "\nParams schema:\n\n```json\n%s\n```\n", indent(m.Params))
	fmt.Fprintf(b, "\nResult schema:\n\n```json\n%s\n```\n", indent(m.Result))
	for _, ex := range m.Examples {
		title := ex.Title
		if title == "" {
			title = "Example"
		}
		req, _ := json.Marshal(Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: m.Name, Params: ex.Params})
		fmt.Fprintf(b, "\n%s:\n\n```json\n%s\n", title, req)
		if len(ex.Result) > 0 {
			resp, _ := json.Marshal(Response{JSONRPC: "2.0", ID: json.RawMessage("1"), Result: ex.Result})
			fmt.Fprintf(b, "%s\n", resp)
		}
		b.WriteString("```\n")
	}
}

func indent(v any) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "null"
	}
	return string(data)
}

func anchor(name string) string {
	return strings.ReplaceAll(name, ".", "")
}
