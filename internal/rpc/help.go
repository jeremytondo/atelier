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

// MethodDoc describes one method.
type MethodDoc struct {
	Name        string       `json:"name"`
	Summary     string       `json:"summary"`
	Description string       `json:"description,omitempty"`
	Safety      Safety       `json:"safety" doc:"read_only, or mutating if the method changes anything."`
	Capability  string       `json:"capability,omitempty" doc:"The capability the method needs; absent if it's always available."`
	Available   bool         `json:"available" doc:"Whether the method's capability is live for this caller right now. If not, calls fail with not_supported."`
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

// Catalog describes every registered method, sorted by name, with
// availability as the capability check in ctx reports it.
func (r *Registry) Catalog(ctx context.Context) Catalog {
	return r.catalog(func(m *Method) bool {
		return m.Capability == "" || r.hasCapability(ctx, m.Capability)
	})
}

// StaticCatalog describes every registered method, sorted by name, without
// probing live capabilities. It's for offline tools and generated reference
// docs, where every method is reported as available.
func (r *Registry) StaticCatalog() Catalog {
	return r.catalog(func(*Method) bool { return true })
}

func (r *Registry) catalog(available func(*Method) bool) Catalog {
	r.mu.RLock()
	methods := make([]*Method, 0, len(r.methods))
	for _, m := range r.methods {
		methods = append(methods, m)
	}
	r.mu.RUnlock()
	sort.Slice(methods, func(i, j int) bool { return methods[i].Name < methods[j].Name })

	c := Catalog{Methods: make([]MethodDoc, 0, len(methods)), ErrorCodes: slices.Clone(errorCodes)}
	for _, m := range methods {
		c.Methods = append(c.Methods, describeMethod(m, available(m)))
	}
	return c
}

// Describe describes one method, if it's registered.
func (r *Registry) Describe(ctx context.Context, name string) (MethodDoc, bool) {
	r.mu.RLock()
	m, ok := r.methods[name]
	r.mu.RUnlock()
	if !ok {
		return MethodDoc{}, false
	}
	return describeMethod(m, m.Capability == "" || r.hasCapability(ctx, m.Capability)), true
}

func describeMethod(m *Method, available bool) MethodDoc {
	return MethodDoc{
		Name:        m.Name,
		Summary:     m.Summary,
		Description: m.Description,
		Safety:      m.Safety,
		Capability:  m.Capability,
		Available:   available,
		Notes:       slices.Clone(m.Notes),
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
		Description: "Returns the live catalog: each method's JSON Schemas, examples, notes, safety tag and capability, plus the error codes. The same catalog is served as Markdown at /llms.txt.",
		Notes: []string{
			"Methods whose capability isn't live are still listed, with available set to false.",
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

> Atelier's JSON-RPC 2.0 API: every method registered on this server, and whether it's available to you. help.all returns the same catalog as JSON.

## Conventions

- Requests are JSON-RPC 2.0: {"jsonrpc": "2.0", "id": 1, "method": "...", "params": {...}}. Params are always an object.
- JSON field names are snake_case. Unknown fields are rejected with bad_request, so check the params schema rather than guessing.
- Every method is tagged read_only or mutating.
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
	switch {
	case m.Capability == "":
		b.WriteString("- Capability: none, always available\n")
	case m.Available:
		fmt.Fprintf(b, "- Capability: `%s` (available)\n", m.Capability)
	default:
		fmt.Fprintf(b, "- Capability: `%s` (not available here; calls fail with not_supported)\n", m.Capability)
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
