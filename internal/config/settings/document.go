package settings

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// MergeText deep-merges an overlay over a base. Arrays replace rather than
// append. Overlay keys are checked against schema and root-only policy.
func MergeText(base, overlay []byte, schema any) ([]byte, error) {
	var baseMap, overlayMap map[string]any
	if _, err := toml.Decode(string(base), &baseMap); err != nil {
		return nil, fmt.Errorf("parse base config: %w", WatchDecodeRefusal(err))
	}
	if _, err := toml.Decode(string(overlay), &overlayMap); err != nil {
		return nil, fmt.Errorf("parse settings overlay: %w", WatchDecodeRefusal(err))
	}
	if _, err := documentKeys(overlay, schema, true, true); err != nil {
		return nil, err
	}
	merged := mergeMaps(baseMap, overlayMap)
	var out bytes.Buffer
	if err := toml.NewEncoder(&out).Encode(merged); err != nil {
		return nil, fmt.Errorf("encode merged config: %w", err)
	}
	return out.Bytes(), nil
}

// WatchDecodeError identifies a TOML refusal safe to show on its own.
type WatchDecodeError struct{ key string }

func (e WatchDecodeError) Error() string { return "ops." + e.key + " has an invalid TOML value" }

// SiteConfigDecodeError identifies a gateway site config decode refusal.
type SiteConfigDecodeError struct{ key string }

func (e SiteConfigDecodeError) Error() string {
	return "gateway." + e.key + " has an invalid TOML value"
}

// HandlesDecodeError identifies a handles config decode refusal.
type HandlesDecodeError struct{ key string }

func (e HandlesDecodeError) Error() string { return "handles." + e.key + " has an invalid TOML value" }

// WatchDecodeRefusal replaces TOML errors for watch, site and handles settings
// with fixed refusals naming only the canonical top-level key.
func WatchDecodeRefusal(err error) error {
	var detail toml.ParseError
	if errors.As(err, &detail) {
		section, suffix, _ := strings.Cut(strings.ToLower(detail.LastKey), ".")
		key, _, _ := strings.Cut(suffix, ".")
		if section == "gateway" && (key == "site_config" || key == "site_config_sites") {
			return SiteConfigDecodeError{key: key}
		}
		if section == "handles" && (key == "manifest_cache_secs" || key == "manifest_timeout_secs" || key == "trust_pins") {
			return HandlesDecodeError{key: key}
		}
		if section == "ops" {
			switch key {
			case "watch_peers", "watch_sites", "watch_doh", "watch_interval", "watch_files_per_pass", "watch_version_hold":
				return WatchDecodeError{key: key}
			}
		}
	}
	return err
}

func mergeMaps(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range overlay {
		if child, ok := value.(map[string]any); ok {
			if baseChild, ok := out[key].(map[string]any); ok {
				out[key] = mergeMaps(baseChild, child)
				continue
			}
		}
		out[key] = value
	}
	return out
}

// DocumentKeys reports leaf keys for source attribution, with a best-effort
// lexical fallback. Use WarningDocumentKeys for display.
func DocumentKeys(data []byte, schema any) []string {
	keys, err := documentKeys(data, schema, false, false)
	if err == nil {
		return keys
	}
	return lexicalKeys(data)
}

func documentKeys(data []byte, schema any, strict, rejectRoot bool) ([]string, error) {
	var document map[string]any
	md, err := toml.Decode(string(data), &document)
	if err != nil {
		return nil, fmt.Errorf("parse settings overlay: %w", err)
	}
	specs := keySpecs(schema)
	var keys []string
	if err := walkDocument(document, "", specs, strict, rejectRoot, &keys); err != nil {
		if unknown, ok := err.(UnknownKeyError); ok {
			for index, key := range md.Keys() {
				path := strings.Join(key, ".")
				if path == unknown.path || strings.HasPrefix(path, unknown.path+".") {
					unknown.ordinal = index + 1
					return nil, unknown
				}
			}
		}
		return nil, err
	}
	sort.Strings(keys)
	return keys, nil
}

func walkDocument(document map[string]any, prefix string, specs map[string]keySpec, strict, rejectRoot bool, keys *[]string) error {
	for name, value := range document {
		if strings.Contains(name, ".") {
			// A quoted dotted key is one literal key. The decoder never reads
			// it as the nested setting of that name, so it supplies nothing.
			// It is still accepted where it was, and refused where an
			// unknown key is, or a root-only setting in the overlay.
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			_, known := specs[path]
			if known && rejectRoot && isRootOnlySpec(specs, path) {
				return RootOnlyKeyError{path: path}
			}
			if !known && !hasKeyPrefix(specs, path+".") && strict {
				return UnknownKeyError{path: path}
			}
			continue
		}
		if !strict {
			// The decoder matches a key to its field ignoring case, so a
			// read of what is set must too. An overlay stays exact: it is
			// merged by exact key.
			name = canonicalSegment(specs, prefix, name)
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if spec, ok := specs[path]; ok {
			if rejectRoot && isRootOnlySpec(specs, path) {
				return RootOnlyKeyError{path: path}
			}
			if spec.assignable {
				*keys = append(*keys, path)
			}
			if hasKeyPrefix(specs, path+".") {
				if err := walkDocumentValue(value, path, specs, strict, rejectRoot, keys); err != nil {
					return err
				}
			}
			continue
		}
		if hasKeyPrefix(specs, path+".") {
			child, ok := value.(map[string]any)
			if !ok {
				return UnknownKeyError{path: path}
			}
			if err := walkDocument(child, path, specs, strict, rejectRoot, keys); err != nil {
				return err
			}
			continue
		}
		if strict {
			return UnknownKeyError{path: path}
		}
	}
	return nil
}

// canonicalSegment returns the spelling of the setting segment under prefix
// that the TOML decoder gives name to: name itself when it is one, else the
// first segment that equals it ignoring case, else name.
func canonicalSegment(specs map[string]keySpec, prefix, name string) string {
	lead := prefix
	if lead != "" {
		lead += "."
	}
	folded := ""
	for key := range specs {
		rest, ok := strings.CutPrefix(key, lead)
		if !ok {
			continue
		}
		segment, _, _ := strings.Cut(rest, ".")
		if segment == name {
			return name
		}
		if folded == "" && strings.EqualFold(segment, name) {
			folded = segment
		}
	}
	if folded != "" {
		return folded
	}
	return name
}

func walkDocumentValue(value any, path string, specs map[string]keySpec, strict, rejectRoot bool, keys *[]string) error {
	switch child := value.(type) {
	case map[string]any:
		return walkDocument(child, path, specs, strict, rejectRoot, keys)
	case []map[string]any:
		for _, element := range child {
			if err := walkDocument(element, path, specs, strict, rejectRoot, keys); err != nil {
				return err
			}
		}
	case []any:
		for _, element := range child {
			if err := walkDocumentValue(element, path, specs, strict, rejectRoot, keys); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasKeyPrefix(specs map[string]keySpec, prefix string) bool {
	for key := range specs {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func lexicalKeys(data []byte) []string {
	section := ""
	seen := make(map[string]struct{})
	for _, line := range strings.Split(string(data), "\n") {
		if name, _, ok := tableHeader(line); ok {
			section = name
			continue
		}
		name := assignmentName(line)
		if name == "" {
			continue
		}
		if section != "" {
			name = section + "." + name
		}
		seen[name] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func reflectedValue(root any, key string) (reflect.Value, error) {
	value := reflect.ValueOf(root)
	for value.IsValid() && value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return reflect.Value{}, fmt.Errorf("%s has no value", key)
		}
		value = value.Elem()
	}
	for _, part := range strings.Split(key, ".") {
		if value.Kind() != reflect.Struct {
			return reflect.Value{}, fmt.Errorf("cannot read config key %s", key)
		}
		found := false
		for i := 0; i < value.NumField(); i++ {
			field := value.Type().Field(i)
			if strings.Split(field.Tag.Get("toml"), ",")[0] == part {
				value = value.Field(i)
				for value.Kind() == reflect.Pointer && !value.IsNil() {
					value = value.Elem()
				}
				found = true
				break
			}
		}
		if !found {
			return reflect.Value{}, fmt.Errorf("cannot read config key %s", key)
		}
	}
	return value, nil
}

func renderValue(value reflect.Value, path string) any {
	return settingValue(value, path, true)
}

func settingValue(value reflect.Value, path string, redact bool) any {
	for value.IsValid() && (value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer) {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if redact && isSecretKey(path) {
		if value.IsValid() && !value.IsZero() {
			if path == "monitor.ping_url" || path == "monitor.fail_url" {
				return maskedMonitorURL(fmt.Sprint(value.Interface()))
			}
			return "<set>"
		}
		return ""
	}
	if !value.IsValid() {
		return nil
	}
	switch value.Kind() {
	case reflect.Struct:
		if !redact && value.Type() == reflect.TypeFor[time.Time]() {
			return value.Interface() // TOML dates can occur in freeform settings.
		}
		out := make(map[string]any)
		for i := 0; i < value.NumField(); i++ {
			field := value.Type().Field(i)
			tagParts := strings.Split(field.Tag.Get("toml"), ",")
			tag := tagParts[0]
			if tag != "" && tag != "-" && field.PkgPath == "" {
				omitEmpty := false
				for _, option := range tagParts[1:] {
					if option == "omitempty" {
						omitEmpty = true
						break
					}
				}
				if omitEmpty && value.Field(i).IsZero() {
					continue
				}
				out[tag] = settingValue(value.Field(i), path+"."+tag, redact)
			}
		}
		return out
	case reflect.Slice, reflect.Array:
		out := make([]any, value.Len())
		for i := 0; i < value.Len(); i++ {
			out[i] = settingValue(value.Index(i), path, redact)
		}
		return out
	case reflect.Map:
		out := make(map[string]any, value.Len())
		iter := value.MapRange()
		for iter.Next() {
			key := fmt.Sprint(iter.Key().Interface())
			out[key] = settingValue(iter.Value(), path+"."+key, redact)
		}
		return out
	case reflect.Float32, reflect.Float64:
		if !redact && math.IsNaN(value.Float()) {
			return settingNaN{} // Compare two TOML NaNs as the same saved value.
		}
		return value.Interface()
	default:
		return value.Interface()
	}
}

type settingNaN struct{}

func maskedMonitorURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<set>"
	}
	return parsed.Scheme + "://" + parsed.Host + "/…"
}

func stringSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}
