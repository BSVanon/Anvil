package api

import (
	"fmt"
	"sort"
	"sync"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

// ServiceDef is one entry in the service registry. The registry feeds two
// views of the same facts:
//
//   - /.well-known/anvil "services": the entries with Public set, for any
//     client to read;
//   - the "features" section of /admin/node and `anvil info`: every entry, for
//     the operator, with the controlling key and where its value was set.
//
// A feature adds its entry by calling RegisterService from an init function in
// its own file (see service_registry_builtin.go for the shape). Later bricks
// register their own: queues, feeds, claim pool, push, relay, OHTTP key-config
// URL, storage and channels each add one line when they exist. Nothing is
// listed for a feature that does not exist yet.
//
// An operator-only switch (Public false) is never listed in the public
// manifest. A public entry's Detail must return only what the node already
// serves to anyone: no paths, no operator state, no secrets.
type ServiceDef struct {
	// Name is the stable identifier, lowercase with underscores.
	Name string
	// Summary is one line for the features view.
	Summary string
	// Key is the setting that controls the entry, as `anvil config get` takes
	// it. Empty when no single key controls it. A non-empty Key must be a real
	// setting key (a test enforces this).
	Key string
	// Public lists the entry in /.well-known/anvil. Leave false for
	// operator-only switches.
	Public bool
	// Available, when set, says whether the entry can be evaluated at all. An
	// entry whose state comes from the effective settings is left out of the
	// view when the settings are unreadable, instead of being shown as off.
	// Public entries read running state only and leave it nil.
	Available func(*FeatureEnv) bool
	// On reports whether the feature is on.
	On func(*FeatureEnv) bool
	// Draining reports a service that continues only its read side.
	Draining func(*FeatureEnv) bool
	// Detail adds public facts while the service is on. Optional.
	Detail func(*FeatureEnv) map[string]any
}

// FeatureEnv is what an entry reads: the running server and, for the
// operator view, the effective settings by key.
type FeatureEnv struct {
	Srv      *Server
	Settings map[string]settings.Entry // nil when unavailable
}

// HasSettings reports whether the effective settings could be read.
func (e *FeatureEnv) HasSettings() bool { return e.Settings != nil }

// Bool reads a boolean setting; false when the key or store is missing.
func (e *FeatureEnv) Bool(key string) bool {
	value, _ := e.Settings[key].Value.(bool)
	return value
}

// NonEmpty reports whether a list or string setting holds anything.
func (e *FeatureEnv) NonEmpty(key string) bool {
	switch value := e.Settings[key].Value.(type) {
	case string:
		return value != ""
	case []any:
		return len(value) > 0
	case []string:
		return len(value) > 0
	}
	return false
}

var (
	serviceMu       sync.RWMutex
	serviceRegistry []ServiceDef
)

// RegisterService adds an entry. It panics on a duplicate or malformed entry,
// since both are programming errors caught at start-up.
func RegisterService(def ServiceDef) {
	if def.Name == "" || def.On == nil {
		panic("api: service registry entry needs a name and an On function")
	}
	if def.Detail != nil && !def.Public {
		panic(fmt.Sprintf("api: service %q has Detail but is not public", def.Name))
	}
	if def.Public && def.Available != nil {
		panic(fmt.Sprintf("api: public service %q must not depend on settings files", def.Name))
	}
	serviceMu.Lock()
	defer serviceMu.Unlock()
	for _, existing := range serviceRegistry {
		if existing.Name == def.Name {
			panic(fmt.Sprintf("api: service %q registered twice", def.Name))
		}
	}
	serviceRegistry = append(serviceRegistry, def)
}

// registeredServices returns a name-sorted copy of the registry.
func registeredServices() []ServiceDef {
	serviceMu.RLock()
	defer serviceMu.RUnlock()
	out := append([]ServiceDef(nil), serviceRegistry...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// publicServices builds the "services" object of /.well-known/anvil. It reads
// only running state, never the settings files.
func (s *Server) publicServices() map[string]any {
	env := &FeatureEnv{Srv: s}
	out := map[string]any{}
	for _, def := range registeredServices() {
		if !def.Public {
			continue
		}
		on := def.On(env)
		draining := def.Draining != nil && def.Draining(env)
		entry := map[string]any{"enabled": on && !draining, "state": "off"}
		if draining {
			entry["state"] = "draining"
		} else if on {
			entry["state"] = "on"
		}
		if (on || draining) && def.Detail != nil {
			for key, value := range def.Detail(env) {
				if key != "enabled" {
					entry[key] = value
				}
			}
		}
		out[def.Name] = entry
	}
	return out
}
