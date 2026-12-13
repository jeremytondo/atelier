package rpc

import (
	"bytes"
	"encoding/json"
)

// DecodeObject reads one JSON object, preserving the raw values. It returns
// a nil map for invalid input. Repeated names have a nil value and make ok
// false, so a provider reply with a unique id can still reach its caller.
// An explicit JSON null is the non-nil raw value "null".
func DecodeObject(data []byte) (fields map[string]json.RawMessage, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, false
	}
	fields = make(map[string]json.RawMessage)
	ok = true
	for dec.More() {
		key, err := dec.Token()
		name, isString := key.(string)
		var value json.RawMessage
		if err != nil || !isString || dec.Decode(&value) != nil {
			return nil, false
		}
		if _, seen := fields[name]; seen {
			value = nil
			ok = false
		}
		fields[name] = value
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') || len(bytes.Trim(data[dec.InputOffset():], " \t\r\n")) > 0 {
		return nil, false
	}
	return fields, ok
}

// DecodeErrorFields requires JSON-RPC's integer code and string message.
// Only object data can carry Atelier hints. Return its unique fields for
// the caller to interpret, leaving Error.Data unset.
func DecodeErrorFields(raw json.RawMessage) (*Error, map[string]json.RawMessage) {
	fields, ok := DecodeObject(raw)
	var code *int
	var message *string
	if !ok || json.Unmarshal(fields["code"], &code) != nil || code == nil ||
		json.Unmarshal(fields["message"], &message) != nil || message == nil {
		return nil, nil
	}
	var data map[string]json.RawMessage
	if d := fields["data"]; len(d) > 0 && d[0] == '{' {
		data, ok = DecodeObject(d)
		if !ok {
			return nil, nil
		}
	}
	return &Error{Code: *code, Message: *message}, data
}
