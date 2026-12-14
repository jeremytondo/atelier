package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func (m methodCommand) parse(args []string, follow bool) (map[string]any, error) {
	params := map[string]any{}
	s := m.Method.Params
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || key == "" {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "%s expects key=value arguments", m.Method.Name)
		}
		if m.StreamLogs && key == "follow" {
			return nil, rpc.NewError(rpc.CodeBadRequest, "use -f to follow the log").WithField(key)
		}
		field := s.Properties[key]
		if field == nil {
			if m.Method.Name == "fleet.tools.upgrade" && (key == "hosts" || key == "tools") {
				return nil, rpc.NewError(rpc.CodeBadRequest, "select hosts and tools with fleet tools preview, then use fleet tools upgrade confirm=PREVIEW_ID").WithField(key)
			}
			return nil, rpc.Errorf(rpc.CodeBadRequest, "unknown field %q for %s", key, m.Method.Name).WithField(key)
		}
		array := field.Type == "array"
		if array {
			field = field.Items
		} else if _, exists := params[key]; exists {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "duplicate field %q", key).WithField(key)
		}
		v, err := scalar(key, value, field)
		if err != nil {
			return nil, err
		}
		if array {
			values, _ := params[key].([]any)
			v = append(values, v)
		}
		params[key] = v
	}
	if follow {
		params["follow"] = true
	}
	return params, nil
}

func scalar(key, value string, field *rpc.Schema) (any, error) {
	if field != nil {
		switch field.Type {
		case "string":
			return value, nil
		case "boolean":
			if value == "true" || value == "false" {
				return value == "true", nil
			}
			return nil, rpc.Errorf(rpc.CodeBadRequest, "%s must be true or false", key).WithField(key)
		case "integer":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, rpc.Errorf(rpc.CodeBadRequest, "%s must be a decimal integer", key).WithField(key)
			}
			return n, nil
		case "number":
			// Keep the original precision, including for exponents.
			n := json.Number(value)
			if _, err := n.Float64(); err != nil || !json.Valid([]byte(value)) {
				return nil, rpc.Errorf(rpc.CodeBadRequest, "%s must be a number", key).WithField(key)
			}
			return n, nil
		}
	}
	return nil, rpc.Errorf(rpc.CodeBadRequest, "use atelier api call for complex field %q", key).WithField(key)
}

func (m methodCommand) keys() []string {
	keys := slices.Sorted(maps.Keys(m.Method.Params.Properties))
	if m.StreamLogs {
		keys = slices.DeleteFunc(keys, func(k string) bool { return k == "follow" })
	}
	return keys
}

func choices(s *rpc.Schema) []string {
	if s.Type == "boolean" {
		return []string{"true", "false"}
	}
	return s.Enum
}

func (m methodCommand) arguments() (string, string) {
	s := m.Method.Params
	name := m.Method.Name[strings.LastIndexByte(m.Method.Name, '.')+1:]
	required := []string{name}
	var optional, alternatives, descriptions []string
	for _, key := range m.keys() {
		p := s.Properties[key]
		field := p
		repeat := ""
		if p.Type == "array" && p.Items != nil {
			field = p.Items
			repeat = "..."
		}
		label := strings.ToUpper(field.Type)
		// Long enums would push every summary in the command tree off
		// screen. Keep their complete choices in the parameter help.
		var detail string
		if values := choices(field); len(values) != 0 {
			if joined := strings.Join(values, "|"); len(joined) <= 60 {
				label = joined
			} else {
				detail = "Allowed values are " + strings.Join(values, ", ") + "."
			}
		}
		arg := key + "=" + label + repeat
		switch {
		case slices.Contains(s.Required, key):
			required = append(required, arg)
		case isAlternative(s, key):
			alternatives = append(alternatives, arg)
		default:
			optional = append(optional, "["+arg+"]")
		}
		desc := field.Type
		if repeat != "" {
			desc += ", repeatable"
		}
		if slices.Contains(s.Required, key) {
			desc += ", required"
		}
		if field.Minimum != nil {
			desc += fmt.Sprintf(", minimum %d", *field.Minimum)
		}
		if field.Maximum != nil {
			desc += fmt.Sprintf(", maximum %d", *field.Maximum)
		}
		description := strings.TrimSpace(p.Description + " " + detail)
		descriptions = append(descriptions, strings.TrimSpace(fmt.Sprintf("%s (%s)  %s", key, desc, description)))
	}
	var help string
	if len(alternatives) > 0 {
		required = append(required, "("+strings.Join(alternatives, " | ")+")")
		help += "\n\nSupply exactly one of " + strings.Join(alternatives, ", ") + "."
	}
	if len(descriptions) != 0 {
		help += "\n\nParameters\n  " + strings.Join(descriptions, "\n  ")
	}
	return strings.Join(append(required, optional...), " "), help
}

func isAlternative(s *rpc.Schema, key string) bool {
	return slices.ContainsFunc(s.OneOf, func(c rpc.PropertyChoice) bool { return c.Required[0] == key })
}

func (m methodCommand) complete(_ *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
	s := m.Method.Params
	seen := map[string]bool{}
	selected := false
	for _, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		seen[key] = true
		selected = selected || isAlternative(s, key)
	}
	var out []string
	for _, key := range m.keys() {
		p := s.Properties[key]
		if selected && isAlternative(s, key) || seen[key] && p.Type != "array" {
			continue
		}
		if p.Type == "array" && p.Items != nil {
			p = p.Items
		}
		if !strings.Contains(prefix, "=") {
			if strings.HasPrefix(key+"=", prefix) {
				out = append(out, key+"=")
			}
			continue
		}
		for _, v := range choices(p) {
			candidate := key + "=" + v
			if !strings.HasPrefix(candidate, prefix) {
				continue
			}
			// Hide combinations already known to be invalid. Missing
			// required fields can still be supplied after this one.
			if m.Validate != nil {
				params, err := m.parse(append(slices.Clone(args), candidate), false)
				raw, _ := encodeParams(params)
				if err == nil && s.Matches(raw) && m.Validate(params) != nil {
					continue
				}
			}
			out = append(out, candidate)
		}
	}
	directive := cobra.ShellCompDirectiveNoFileComp
	if !strings.Contains(prefix, "=") {
		directive |= cobra.ShellCompDirectiveNoSpace
	}
	return out, directive
}
