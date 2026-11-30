package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Assignment is one validated key/value edit. Literal is always valid TOML.
type Assignment struct {
	Key     string
	Value   any
	Literal string
}

// TOMLLiteral renders a JSON-compatible value as a single-line TOML literal.
// It is used by the admin API so HTTP changes pass through ParseAssignment and
// the same Store validation as CLI changes.
func TOMLLiteral(value any) (string, error) {
	if value == nil {
		return "", fmt.Errorf("null is not a TOML value")
	}
	switch v := value.(type) {
	case string:
		return strconv.Quote(v), nil
	case bool:
		return strconv.FormatBool(v), nil
	case json.Number:
		if _, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return string(v), nil
		}
		if n, err := strconv.ParseFloat(string(v), 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return string(v), nil
		}
		return "", fmt.Errorf("invalid number")
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return "", fmt.Errorf("invalid number")
		}
		return strconv.FormatFloat(v, 'g', -1, 64), nil
	}

	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Interface || rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "", fmt.Errorf("null is not a TOML value")
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(rv.Uint(), 10), nil
	case reflect.Slice, reflect.Array:
		items := make([]string, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			literal, err := TOMLLiteral(rv.Index(i).Interface())
			if err != nil {
				return "", err
			}
			items[i] = literal
		}
		return "[" + strings.Join(items, ", ") + "]", nil
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return "", fmt.Errorf("TOML table keys must be strings")
		}
		keys := rv.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		items := make([]string, 0, len(keys))
		for _, key := range keys {
			literal, err := TOMLLiteral(rv.MapIndex(key).Interface())
			if err != nil {
				return "", err
			}
			items = append(items, strconv.Quote(key.String())+"="+literal)
		}
		return "{" + strings.Join(items, ", ") + "}", nil
	default:
		return "", fmt.Errorf("unsupported TOML value")
	}
}

// ParseAssignment parses section[.sub].key=value against the reflected schema.
func ParseAssignment(schema any, text string) (Assignment, error) {
	key, raw, ok := strings.Cut(text, "=")
	if !ok {
		return Assignment{}, fmt.Errorf("assignment must be section.key=value")
	}
	key = strings.TrimSpace(key)
	raw = strings.TrimSpace(raw)
	if strings.Count(key, ".") < 1 || strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".") {
		return Assignment{}, fmt.Errorf("invalid config key %q", key)
	}
	if spec, ok := keySpecs(schema)[key]; !ok || !spec.assignable {
		return Assignment{}, fmt.Errorf("unknown config key %q", key)
	}
	if raw == "" {
		return Assignment{}, fmt.Errorf("%s: value is empty", key)
	}
	if strings.ContainsAny(raw, "\r\n") {
		return Assignment{}, fmt.Errorf("%s: multi-line values require edit by hand", key)
	}

	value, literal, err := decodeLiteral(raw)
	if err != nil {
		return Assignment{}, fmt.Errorf("%s: %w", key, err)
	}
	return Assignment{Key: key, Value: value, Literal: literal}, nil
}

func decodeLiteral(raw string) (any, string, error) {
	var decoded map[string]any
	if _, err := toml.Decode("v = "+raw+"\n", &decoded); err == nil {
		return decoded["v"], raw, nil
	}

	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(map[string]any{"v": raw}); err != nil {
		return nil, "", fmt.Errorf("quote bare string: %w", err)
	}
	line := strings.TrimSpace(encoded.String())
	_, literal, ok := strings.Cut(line, "=")
	if !ok {
		return nil, "", fmt.Errorf("quote bare string")
	}
	literal = strings.TrimSpace(literal)
	return raw, literal, nil
}
