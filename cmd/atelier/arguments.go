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

// The subject is the only positional field. All other scalar options
// take their wire types, constraints and completions from the registry.
var subjects = map[string]string{
	"job.recover": "job_id", "job.get": "job_id", "job.wait": "job_id", "job.cancel": "job_id",
	"service.restart": "name", "service.repair": "name", "service.logs": "name",
	"os.switch": "channel", "mac.notify": "title", "mac.window.cycle": "direction",
	"mac.window.arrange": "arrangement", "mac.desktop.delete": "id", "mac.quick_app.toggle": "app",
}

func flagName(key string) string { return strings.ReplaceAll(key, "_", "-") }

func (m methodCommand) flags(cmd *cobra.Command) {
	for _, k := range m.keys() {
		if k == subjects[m.Method.Name] {
			continue
		}
		name := flagName(k)
		p := m.Method.Params.Properties[k]
		usage := p.Description
		if usage == "" {
			usage = "set " + strings.ReplaceAll(k, "_", " ")
		}
		if len(p.Enum) > 0 {
			usage += " (" + strings.Join(p.Enum, ", ") + ")"
		}
		cmd.Flags().Var(&argumentValue{kind: p.Type}, name, usage)
		if p.Type == "boolean" {
			cmd.Flags().Lookup(name).NoOptDefVal = "true"
		}
		if len(p.Enum) > 0 {
			cmd.RegisterFlagCompletionFunc(name, cobra.FixedCompletions(p.Enum, cobra.ShellCompDirectiveNoFileComp))
		}
	}
}

// Preserve empty values and explicit false and validate duplicates before dispatch.
type argumentValue struct {
	kind   string
	values []string
}

func (v *argumentValue) Set(s string) error { v.values = append(v.values, s); return nil }
func (v *argumentValue) String() string     { return strings.Join(v.values, ",") }
func (v *argumentValue) Type() string {
	if v.kind == "boolean" {
		return "bool"
	}
	return v.kind
}

func (m methodCommand) parse(cmd *cobra.Command, args []string, follow, completing bool) (map[string]any, error) {
	params := map[string]any{}
	subject := subjects[m.Method.Name]
	var legacy bool
	if len(args) == 1 {
		key, _, assignment := strings.Cut(args[0], "=")
		// Notification titles are arbitrary text, including URLs. Reject
		// only assignments to the method's own former parameter names.
		legacy = assignment && (m.Method.Name != "mac.notify" || m.Method.Params.Properties[key] != nil)
	}
	if len(args) > 1 || len(args) > 0 && (subject == "" || legacy) {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "use a positional subject and --flags instead of key=value. See %s --help", cmd.CommandPath())
	}
	for _, key := range m.keys() {
		field := m.Method.Params.Properties[key]
		values := args
		if key != subject {
			values = cmd.Flags().Lookup(flagName(key)).Value.(*argumentValue).values
		}
		array := field.Type == "array"
		if array {
			field = field.Items
		} else if completing && len(values) > 1 {
			// Cobra parses options twice when completing a positional.
			values = values[len(values)-1:]
		} else if len(values) > 1 {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "duplicate option --%s", flagName(key)).WithField(key)
		}
		for _, value := range values {
			v, err := scalar(key, value, field)
			if err != nil {
				return nil, err
			}
			if array {
				list, _ := params[key].([]any)
				v = append(list, v)
			}
			params[key] = v
		}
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
		arg := "--" + flagName(key)
		if key == "timeout" {
			label = "DURATION"
		}
		if p.Type != "boolean" {
			arg += " " + label + repeat
		}
		if key == subjects[m.Method.Name] {
			arg = strings.ToUpper(key)
			if p.Enum != nil {
				detail = "Allowed values are " + strings.Join(p.Enum, ", ") + "."
			}
		}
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

func (m methodCommand) complete(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
	var out []string
	k := subjects[m.Method.Name]
	if p := m.Method.Params.Properties[k]; len(args) == 0 && p != nil {
		for _, v := range p.Enum {
			if !strings.HasPrefix(v, prefix) {
				continue
			}
			if m.Validate != nil {
				params, err := m.parse(cmd, []string{v}, false, true)
				if err != nil || m.Validate(params) != nil {
					continue
				}
			}
			out = append(out, v)
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}
