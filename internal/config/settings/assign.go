package settings

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

// Assignment is one validated key/value edit. Literal is always valid TOML.
type Assignment struct {
	Key     string
	Value   any
	Literal string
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
