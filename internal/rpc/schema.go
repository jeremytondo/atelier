package rpc

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schema is the subset of JSON Schema the registry generates and enforces.
// Its keys are JSON Schema keywords, so they keep JSON Schema's spelling.
type Schema struct {
	Type        string             `json:"type,omitempty"`
	Format      string             `json:"format,omitempty"`
	Description string             `json:"description,omitempty"`
	Properties  map[string]*Schema `json:"properties,omitempty"`
	Required    []string           `json:"required,omitempty"`
	OneOf       []PropertyChoice   `json:"oneOf,omitempty"`
	Enum        []string           `json:"enum,omitempty"`
	Minimum     *int64             `json:"minimum,omitempty"`
	Maximum     *int64             `json:"maximum,omitempty"`
	// AdditionalProperties is false for a struct, which rejects unknown
	// fields, or the schema of a map's values.
	AdditionalProperties any     `json:"additionalProperties,omitempty"`
	Items                *Schema `json:"items,omitempty"`
	// Nullable allows null for a typed value, including pointer elements of
	// arrays and maps. It's OpenAPI's keyword, as Type holds one name.
	Nullable bool `json:"nullable,omitempty"`
}

// PropertyChoice is the only supported oneOf branch. Each branch requires
// one distinct property declared by the enclosing object.
type PropertyChoice struct {
	Required [1]string `json:"required"`
}

// JSONSchema describes Schema itself, which is recursive, wherever the
// catalog includes one.
func (Schema) JSONSchema() *Schema {
	return &Schema{Type: "object", Description: "A JSON Schema."}
}

// UnmarshalJSON reads a schema back, such as one from a help.all response,
// keeping additionalProperties as either false or a *Schema.
func (s *Schema) UnmarshalJSON(data []byte) error {
	type plain Schema
	var aux struct {
		plain
		AdditionalProperties json.RawMessage `json:"additionalProperties,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*s = Schema(aux.plain)
	switch raw := bytes.TrimSpace(aux.AdditionalProperties); {
	case len(raw) == 0:
	case raw[0] == '{':
		var extra Schema
		if err := json.Unmarshal(raw, &extra); err != nil {
			return err
		}
		s.AdditionalProperties = &extra
	default:
		var allowed bool
		if err := json.Unmarshal(raw, &allowed); err != nil {
			return err
		}
		if !allowed {
			s.AdditionalProperties = false
		}
	}
	return nil
}

// schemaProvider is implemented by types that describe their own schema
// instead of having it generated from their fields.
type schemaProvider interface{ JSONSchema() *Schema }

var (
	snakeCase       = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	providerType    = reflect.TypeFor[schemaProvider]()
	timeType        = reflect.TypeFor[time.Time]()
	rawMessageType  = reflect.TypeFor[json.RawMessage]()
	numberType      = reflect.TypeFor[json.Number]()
	textMarshalType = reflect.TypeFor[encoding.TextMarshaler]()
)

// SchemaFor generates the schema of a Go type from its encoding/json shape.
//
// A struct becomes an object with additionalProperties false. Its properties
// are named by their json tags, which must be snake_case; a field is required
// unless its tag says omitempty or omitzero. A `doc:"..."` tag becomes the
// property's description. It panics on a type JSON can't represent, a
// recursive type, or a field name that isn't snake_case, since those are
// programming errors found at registration.
func SchemaFor[T any]() *Schema {
	return schemaOf(reflect.TypeFor[T](), nil)
}

func schemaOf(t reflect.Type, seen []reflect.Type) *Schema {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(providerType) {
		return reflect.New(t).Interface().(schemaProvider).JSONSchema()
	}
	switch t {
	case timeType:
		return &Schema{Type: "string", Format: "date-time"}
	case rawMessageType:
		return &Schema{}
	case numberType:
		return &Schema{Type: "number"}
	}
	// encoding/json writes these as strings, as it does []byte in base64.
	if t.Kind() != reflect.Interface && (t.Implements(textMarshalType) || reflect.PointerTo(t).Implements(textMarshalType)) {
		return &Schema{Type: "string"}
	}
	if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		return &Schema{Type: "string", Format: "byte"}
	}
	if slices.Contains(seen, t) {
		panic(fmt.Sprintf("rpc: recursive type %s needs a JSONSchema method", t))
	}
	seen = append(seen, t)

	switch t.Kind() {
	case reflect.Bool:
		return &Schema{Type: "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &Schema{Type: "integer"}
	case reflect.Float32, reflect.Float64:
		return &Schema{Type: "number"}
	case reflect.String:
		return &Schema{Type: "string"}
	case reflect.Interface:
		return &Schema{}
	case reflect.Slice, reflect.Array:
		return &Schema{Type: "array", Items: elemSchema(t.Elem(), seen)}
	case reflect.Map:
		if t.Key().Kind() != reflect.String && !t.Key().Implements(textMarshalType) {
			break
		}
		return &Schema{Type: "object", AdditionalProperties: elemSchema(t.Elem(), seen)}
	case reflect.Struct:
		s := &Schema{Type: "object", Properties: map[string]*Schema{}, AdditionalProperties: false}
		addFields(s, t, seen)
		if len(s.Properties) == 0 {
			s.Properties = nil // as it reads back from JSON
		}
		return s
	}
	panic(fmt.Sprintf("rpc: type %s has no JSON schema", t))
}

// elemSchema is the schema of an array's items or a map's values, which may
// be null if they're pointers.
func elemSchema(t reflect.Type, seen []reflect.Type) *Schema {
	s := schemaOf(t, seen)
	if t.Kind() == reflect.Pointer && s.Type != "" {
		c := *s
		c.Nullable = true
		s = &c
	}
	return s
}

// addFields adds a struct's fields to an object schema, flattening untagged
// embedded structs the way encoding/json does. It refuses embedded pointers
// to structs, which encoding/json can't always decode into.
func addFields(s *Schema, t reflect.Type, seen []reflect.Type) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			if f.Type.Kind() == reflect.Pointer && f.Type.Elem().Kind() == reflect.Struct {
				panic(fmt.Sprintf("rpc: %s embeds pointer %s; embed the struct by value or give it a json name", t, f.Type))
			}
			if f.Type.Kind() == reflect.Struct {
				if slices.Contains(seen, f.Type) {
					panic(fmt.Sprintf("rpc: recursive type %s needs a JSONSchema method", f.Type))
				}
				addFields(s, f.Type, append(seen, f.Type))
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if !snakeCase.MatchString(name) {
			panic(fmt.Sprintf("rpc: field %s.%s is named %q; JSON names must be snake_case", t, f.Name, name))
		}
		if _, dup := s.Properties[name]; dup {
			panic(fmt.Sprintf("rpc: %s has two fields named %q", t, name))
		}
		prop := schemaOf(f.Type, seen)
		if doc := f.Tag.Get("doc"); doc != "" {
			c := *prop
			c.Description = doc
			prop = &c
		}
		s.Properties[name] = prop
		if !slices.Contains(strings.Split(opts, ","), "omitempty") && !slices.Contains(strings.Split(opts, ","), "omitzero") {
			s.Required = append(s.Required, name)
		}
	}
}

// Matches reports whether data is one JSON value conforming to s. It keeps
// validation details, which can include private result keys, out of errors.
func (s *Schema) Matches(data []byte) bool {
	return s.validate(data) == nil
}

// ValidateParams checks user-supplied parameters with the same field errors
// as dispatch. Use Matches for private results whose keys must not leak.
func (s *Schema) ValidateParams(data []byte) *Error {
	return s.validate(data)
}

// validate reads the original JSON, including opaque subtrees. Decoding
// directly to a map would silently keep only the last value for each key.
func (s *Schema) validate(data []byte) *Error {
	v, err := decodeValue(data)
	if err != nil {
		return err
	}
	return s.check(v, "", true)
}

func decodeValue(data []byte) (any, *Error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	// Token alone doesn't enforce encoding/json's nesting limit. Check the
	// syntax first, including for in-process calls that bypass parseRequest.
	if !json.Valid(data) {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, NewError(CodeBadRequest, "invalid JSON: "+err.Error())
		}
		return nil, NewError(CodeBadRequest, "invalid JSON: unexpected data after the value")
	}
	var path bytes.Buffer
	return readValue(dec, &path)
}

// readValue consumes one value of syntactically valid JSON. Token unescapes
// object keys before comparison. Truncate the shared buffer after each child
// so siblings reuse its capacity even when a child grew it.
func readValue(dec *json.Decoder, path *bytes.Buffer) (any, *Error) {
	base := path.Len()
	token, _ := dec.Token()
	switch token {
	case json.Delim('{'):
		obj := make(map[string]any)
		for dec.More() {
			key, _ := dec.Token()
			k := key.(string)
			if base != 0 {
				path.WriteByte('.')
			}
			path.WriteString(k)
			if _, seen := obj[k]; seen {
				field := path.String()
				return nil, Errorf(CodeBadRequest, "duplicate field %q", field).WithField(field)
			}
			value, err := readValue(dec, path)
			path.Truncate(base)
			if err != nil {
				return nil, err
			}
			obj[k] = value
		}
		dec.Token() // }
		return obj, nil
	case json.Delim('['):
		var items []any
		for dec.More() {
			path.WriteByte('[')
			path.WriteString(strconv.Itoa(len(items)))
			path.WriteByte(']')
			value, err := readValue(dec, path)
			path.Truncate(base)
			if err != nil {
				return nil, err
			}
			items = append(items, value)
		}
		dec.Token() // ]
		return items, nil
	default:
		return token, nil
	}
}

// validateResultExample checks a result example, preserving its existing null rules.
func (s *Schema) validateResultExample(data []byte) *Error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return NewError(CodeBadRequest, "invalid JSON: "+err.Error())
	}
	if _, err := dec.Token(); err != io.EOF {
		return NewError(CodeBadRequest, "invalid JSON: unexpected data after the value")
	}
	return s.check(v, "", false)
}

// check matches keys exactly and validates types, formats and required
// properties. For calls, presence and nullability are independent.
func (s *Schema) check(v any, path string, strictNull bool) *Error {
	at := "params"
	if path != "" {
		at = fmt.Sprintf("field %q", path)
	}
	if v == nil {
		if s.Type == "" || s.Nullable {
			return nil
		}
		return Errorf(CodeBadRequest, "%s must be %s %s, not null", at, article(s.Type), s.Type).WithField(path)
	}
	if s.Type != "" && !hasType(v, s.Type) {
		return Errorf(CodeBadRequest, "%s must be %s %s", at, article(s.Type), s.Type).WithField(path)
	}
	switch v := v.(type) {
	case json.Number:
		if s.Minimum != nil || s.Maximum != nil {
			// Int64 saturates on overflow. An integer beyond one end of
			// int64 still satisfies a bound at the opposite end.
			n, err := v.Int64()
			if s.Minimum != nil && (n < *s.Minimum || err != nil && n < 0) {
				return Errorf(CodeBadRequest, "%s must be at least %d", at, *s.Minimum).WithField(path)
			}
			if s.Maximum != nil && (n > *s.Maximum || err != nil && n > 0) {
				return Errorf(CodeBadRequest, "%s must be at most %d", at, *s.Maximum).WithField(path)
			}
		}
	case string:
		if len(s.Enum) != 0 && !slices.Contains(s.Enum, v) {
			return Errorf(CodeBadRequest, "%s must be one of %s", at, strings.Join(s.Enum, ", ")).WithField(path)
		}
		if s.Format == "date-time" {
			if err := new(time.Time).UnmarshalText([]byte(v)); err != nil {
				return Errorf(CodeBadRequest, "%s must be an RFC 3339 date-time", at).WithField(path)
			}
		}
	case map[string]any:
		for _, k := range sortedKeys(v) {
			field := joinPath(path, k)
			prop, ok := s.Properties[k]
			if !ok {
				extra, isSchema := s.AdditionalProperties.(*Schema)
				if !isSchema {
					if s.AdditionalProperties == false {
						return Errorf(CodeBadRequest, "unknown field %q", field).WithField(field)
					}
					continue
				}
				prop = extra
			} else if !strictNull && v[k] == nil {
				continue // Preserve the null convention for result examples.
			}
			if err := prop.check(v[k], field, strictNull); err != nil {
				return err
			}
		}
		present := func(name string) bool {
			value, ok := v[name]
			return ok && (strictNull || value != nil)
		}
		for _, k := range s.Required {
			if !present(k) {
				field := joinPath(path, k)
				return Errorf(CodeBadRequest, "missing required field %q", field).WithField(field)
			}
		}
		if len(s.OneOf) != 0 {
			field := s.OneOf[0].Required[0]
			count := 0
			for _, branch := range s.OneOf {
				name := branch.Required[0]
				if present(name) {
					count++
					if count == 2 {
						field = name
						break
					}
				}
			}
			if count != 1 {
				names := make([]string, len(s.OneOf))
				for i, branch := range s.OneOf {
					names[i] = branch.Required[0]
				}
				return Errorf(CodeBadRequest, "%s must include exactly one of %s", at, strings.Join(names, ", ")).WithField(joinPath(path, field))
			}
		}
	case []any:
		if s.Items == nil {
			return nil
		}
		for i, item := range v {
			if err := s.Items.check(item, path+"["+strconv.Itoa(i)+"]", strictNull); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasType(v any, typ string) bool {
	switch v := v.(type) {
	case map[string]any:
		return typ == "object"
	case []any:
		return typ == "array"
	case string:
		return typ == "string"
	case bool:
		return typ == "boolean"
	case json.Number:
		return typ == "number" || typ == "integer" && !strings.ContainsAny(v.String(), ".eE")
	}
	return false
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func article(typ string) string {
	if typ == "object" || typ == "array" || typ == "integer" {
		return "an"
	}
	return "a"
}

// The keywords, types and formats ParseSchema accepts: those Schema has and
// the validator enforces.
var (
	schemaTypes   = []string{"object", "array", "string", "integer", "number", "boolean"}
	schemaFormats = []string{"date-time"}
)

// maxSchemaDepth bounds how deeply a schema ParseSchema reads may nest.
const maxSchemaDepth = 32

// ParseSchema reads a JSON Schema that comes from outside the server, such
// as one a provider registers, strictly: it may use only the keywords Schema
// has, with values of the right types.
// Property names must be snake_case, required must name properties, and
// additionalProperties must be false or a schema. Anything else fails with
// bad_request, as a keyword the validator would ignore can't be enforced.
func ParseSchema(data []byte) (*Schema, *Error) {
	v, err := decodeValue(data)
	if err != nil {
		return nil, err
	}
	if err := checkSchema(v, "", 0); err != nil {
		return nil, err
	}
	var s Schema
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, Errorf(CodeBadRequest, "invalid schema: %v", err)
	}
	return &s, nil
}

// Visit JSON fields in a stable order so the same error is reported first.
func sortedKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func checkSchema(v any, path string, depth int) *Error {
	at := "the schema"
	if path != "" {
		at = fmt.Sprintf("schema %q", path)
	}
	if depth > maxSchemaDepth {
		return Errorf(CodeBadRequest, "%s nests more than %d levels deep", at, maxSchemaDepth)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return Errorf(CodeBadRequest, "%s must be an object", at)
	}
	typ, _ := obj["type"].(string)
	var minimum, maximum *int64
	for _, k := range sortedKeys(obj) {
		val := obj[k]
		bad := func(format string, args ...any) *Error {
			return Errorf(CodeBadRequest, "%s: %q %s", at, k, fmt.Sprintf(format, args...))
		}
		switch k {
		case "type":
			if s, ok := val.(string); !ok || !slices.Contains(schemaTypes, s) {
				return bad("must be one of %s", strings.Join(schemaTypes, ", "))
			}
		case "format":
			if s, ok := val.(string); !ok || !slices.Contains(schemaFormats, s) {
				return bad("must be one of %s", strings.Join(schemaFormats, ", "))
			}
			if typ != "string" {
				return bad("needs type string")
			}
		case "enum":
			values, ok := val.([]any)
			if typ != "string" || !ok || len(values) == 0 {
				return bad("needs type string and a nonempty array of strings")
			}
			seen := map[string]bool{}
			for _, value := range values {
				name, ok := value.(string)
				if !ok || seen[name] {
					return bad("must contain distinct strings")
				}
				seen[name] = true
			}
		case "minimum", "maximum":
			n, ok := val.(json.Number)
			bound, err := n.Int64()
			if typ != "integer" || !ok || err != nil {
				return bad("needs type integer and a signed 64-bit integer bound")
			}
			if k == "minimum" {
				minimum = &bound
			} else {
				maximum = &bound
			}
		case "oneOf":
			branches, ok := val.([]any)
			if typ != "object" || !ok || len(branches) < 2 {
				return bad("needs type object and at least two alternatives")
			}
			props, _ := obj["properties"].(map[string]any)
			required, _ := obj["required"].([]any)
			seen := map[string]bool{}
			for _, item := range required {
				if name, ok := item.(string); ok {
					seen[name] = true
				}
			}
			for i, branch := range branches {
				arm, _ := branch.(map[string]any)
				for _, key := range sortedKeys(arm) {
					if key != "required" {
						return bad("branch %d uses unsupported keyword %q", i, key)
					}
				}
				names, _ := arm["required"].([]any)
				if len(names) != 1 {
					return bad("branch %d must require a single property", i)
				}
				name, _ := names[0].(string)
				if _, ok := props[name]; !ok || seen[name] {
					return bad("branch %d must name a distinct optional property, got %q", i, name)
				}
				seen[name] = true
			}
		case "description":
			if _, ok := val.(string); !ok {
				return bad("must be a string")
			}
		case "nullable":
			if _, ok := val.(bool); !ok {
				return bad("must be a boolean")
			}
		case "properties":
			if typ != "object" {
				return bad("needs type object")
			}
			props, ok := val.(map[string]any)
			if !ok {
				return bad("must be an object")
			}
			for _, name := range sortedKeys(props) {
				if !snakeCase.MatchString(name) {
					return bad("names %q, which isn't snake_case", name)
				}
				if err := checkSchema(props[name], joinPath(path, "properties."+name), depth+1); err != nil {
					return err
				}
			}
		case "required":
			if typ != "object" {
				return bad("needs type object")
			}
			names, ok := val.([]any)
			if !ok {
				return bad("must be an array of property names")
			}
			props, _ := obj["properties"].(map[string]any)
			seen := map[string]bool{}
			for _, n := range names {
				name, ok := n.(string)
				if !ok {
					return bad("must be an array of property names")
				}
				if _, ok := props[name]; !ok || seen[name] {
					return bad("names %q, which isn't a property or is named twice", name)
				}
				seen[name] = true
			}
		case "additionalProperties":
			if typ != "object" {
				return bad("needs type object")
			}
			if val == false {
				continue
			}
			if _, ok := val.(map[string]any); !ok {
				return bad("must be false or a schema")
			}
			if err := checkSchema(val, joinPath(path, "additionalProperties"), depth+1); err != nil {
				return err
			}
		case "items":
			if typ != "array" {
				return bad("needs type array")
			}
			if err := checkSchema(val, joinPath(path, "items"), depth+1); err != nil {
				return err
			}
		default:
			return Errorf(CodeBadRequest, "%s uses unsupported keyword %q", at, k)
		}
	}
	if minimum != nil && maximum != nil && *minimum > *maximum {
		return Errorf(CodeBadRequest, "%s: minimum exceeds maximum", at)
	}
	return nil
}
