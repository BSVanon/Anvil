package settings

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// ApplyMode tells callers when a successful setting change takes effect.
type ApplyMode string

const (
	AppliesRestart ApplyMode = "restart"
	AppliesNow     ApplyMode = "now"
)

// Source identifies the layer that supplied an effective value.
type Source string

const (
	SourceDefault Source = "default"
	SourceBase    Source = "base"
	SourceOverlay Source = "overlay"
)

// Key describes one reflected TOML leaf.
type Key struct {
	Name     string `json:"name"`
	RootOnly bool   `json:"root_only"`
	Secret   bool   `json:"secret"`
}

// Entry is the redacted effective value and its settings metadata.
type Entry struct {
	Key      string    `json:"key"`
	Value    any       `json:"value"`
	Source   Source    `json:"source"`
	RootOnly bool      `json:"root_only"`
	Applies  ApplyMode `json:"applies"`
}

type keySpec struct {
	typ        reflect.Type
	assignable bool
}

func isSecretKey(path string) bool {
	leaf := strings.ToLower(path[strings.LastIndex(path, ".")+1:])
	return leaf == "api_key" || leaf == "auth_token" || leaf == "token" ||
		leaf == "ping_url" || leaf == "fail_url" ||
		leaf == "alert_webhook_url" ||
		leaf == "secret" || leaf == "password" || leaf == "wif" ||
		leaf == "private_key" || leaf == "tls_key" ||
		strings.HasSuffix(leaf, "_wif") || strings.HasSuffix(leaf, "_tls_key") ||
		strings.HasSuffix(leaf, "_api_key") || strings.HasSuffix(leaf, "_auth_token") ||
		strings.HasSuffix(leaf, "_token") || strings.HasSuffix(leaf, "_secret") ||
		strings.HasSuffix(leaf, "_password") || strings.HasSuffix(leaf, "_private_key")
}

// Applies reports when key takes effect. Brick A performs the live operator
// key swap; this package only publishes the contract.
func Applies(key string) ApplyMode {
	if key == "api.operator_keys" || key == "storage.draining" || key == "upgrade.discovery" || key == "upgrade.discovery_address" || key == "node.settings_restart_hour" ||
		key == "ops.root_observation" {
		return AppliesNow
	}
	return AppliesRestart
}

// KnownKeys reflects the TOML tags on schema, including nested structs.
func KnownKeys(schema any) []Key {
	specs := keySpecs(schema)
	keys := make([]Key, 0, len(specs))
	for name, spec := range specs {
		if !spec.assignable {
			continue
		}
		keys = append(keys, Key{
			Name: name, RootOnly: isRootOnlySpec(specs, name), Secret: hasSecretPath(spec.typ, name),
		})
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
	return keys
}

func keySpecs(schema any) map[string]keySpec {
	t := reflect.TypeOf(schema)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	out := make(map[string]keySpec)
	if t == nil || t.Kind() != reflect.Struct {
		return out
	}
	walkKeyTypes(t, "", true, out)
	return out
}

func walkKeyTypes(t reflect.Type, prefix string, assignable bool, out map[string]keySpec) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag := strings.Split(field.Tag.Get("toml"), ",")[0]
		if tag == "" || tag == "-" || field.PkgPath != "" {
			continue
		}
		path := tag
		if prefix != "" {
			path = prefix + "." + tag
		}
		ft := field.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct {
			walkKeyTypes(ft, path, assignable, out)
			continue
		}
		out[path] = keySpec{typ: field.Type, assignable: assignable}
		if ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array {
			for ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array || ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walkKeyTypes(ft, path, false, out)
			}
		}
	}
}

func hasSecretPath(t reflect.Type, path string) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if isSecretKey(path) {
		return true
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag := strings.Split(field.Tag.Get("toml"), ",")[0]
		if tag != "" && tag != "-" && hasSecretPath(field.Type, path+"."+tag) {
			return true
		}
	}
	return false
}

// ValidatePolicyCoverage lets tests ensure new root-sensitive tags cannot
// silently bypass the root-only table. Secret-like names are classified
// directly by isSecretKey and therefore need no second policy table.
func ValidatePolicyCoverage(schema any) error {
	for name := range keySpecs(schema) {
		if rootOnlyLike(name) && !IsRootOnly(name) {
			return fmt.Errorf("root-only table missing %s", name)
		}
	}
	return nil
}

func isRootOnlySpec(specs map[string]keySpec, path string) bool {
	if IsRootOnly(path) {
		return true
	}
	prefix := path + "."
	for name := range specs {
		if strings.HasPrefix(name, prefix) && IsRootOnly(name) {
			return true
		}
	}
	return false
}
