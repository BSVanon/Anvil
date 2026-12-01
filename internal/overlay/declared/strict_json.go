package declared

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

var jsonUnmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

// validateExactJSONMembers applies byte-exact matching to fixed grammar member
// names before encoding/json performs its deliberately case-insensitive match.
// Map keys remain author-chosen; their values are still checked recursively.
func validateExactJSONMembers(data []byte, target any) error {
	typ := reflect.TypeOf(target)
	if typ == nil || typ.Kind() != reflect.Pointer {
		return fmt.Errorf("exact JSON target must be a pointer")
	}
	return validateExactJSONValue(bytes.TrimSpace(data), typ.Elem())
}

func validateExactJSONValue(data []byte, typ reflect.Type) error {
	data = bytes.TrimSpace(data)
	for typ.Kind() == reflect.Pointer {
		if bytes.Equal(data, []byte("null")) {
			return nil
		}
		if typ.Implements(jsonUnmarshalerType) {
			return nil
		}
		typ = typ.Elem()
	}
	if typ.Implements(jsonUnmarshalerType) || (typ.Kind() != reflect.Pointer && reflect.PointerTo(typ).Implements(jsonUnmarshalerType)) {
		return nil
	}
	switch typ.Kind() {
	case reflect.Struct:
		if len(data) == 0 || data[0] != '{' {
			return fail(CodeInvalid, "grammar member has the wrong kind")
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(data, &members); err != nil {
			return nil // The real decoder reports the kind or syntax error.
		}
		fields := make(map[string]reflect.Type, typ.NumField())
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name != "" && name != "-" {
				fields[name] = field.Type
			}
		}
		for name, raw := range members {
			fieldType, exact := fields[name]
			if !exact {
				return fail(CodeInvalid, "object has an invalid grammar member name")
			}
			if err := validateExactJSONValue(raw, fieldType); err != nil {
				return atLocation(err, name)
			}
		}
	case reflect.Slice, reflect.Array:
		if typ == reflect.TypeOf(json.RawMessage{}) {
			return nil
		}
		if bytes.Equal(data, []byte("null")) {
			return nil
		}
		if len(data) == 0 || data[0] != '[' {
			return fail(CodeInvalid, "grammar member has the wrong kind")
		}
		var elements []json.RawMessage
		if err := json.Unmarshal(data, &elements); err != nil {
			return nil
		}
		for i, raw := range elements {
			if err := validateExactJSONValue(raw, typ.Elem()); err != nil {
				return atLocation(err, i)
			}
		}
	case reflect.Map:
		if bytes.Equal(data, []byte("null")) {
			return nil
		}
		if len(data) == 0 || data[0] != '{' {
			return fail(CodeInvalid, "grammar member has the wrong kind")
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(data, &members); err != nil {
			return nil
		}
		for _, raw := range members {
			if err := validateExactJSONValue(raw, typ.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}
