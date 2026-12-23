package operations

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

// BindRefusedAdvertNames pairs a recovered manager with the one orphaned
// service its readable but refused declaration names. An unreadable or
// ambiguous binding leaves both names separate.
func BindRefusedAdvertNames(dir string, names []AdvertNames) []AdvertNames {
	if dir == "" {
		return names
	}
	available := make(map[string]bool)
	pairs := make(map[string]string)
	claimed := make(map[string]int)
	for _, name := range names {
		if name.Service != "" {
			available[name.Service] = true
		} else if service := declared.AdvertBinding(dir, name.Manager); service != "" {
			pairs[name.Manager] = service
			claimed[service]++
		}
	}
	for i := range names {
		if service := pairs[names[i].Manager]; available[service] && claimed[service] == 1 {
			names[i].Service = service
			delete(available, service)
		}
	}
	return slices.DeleteFunc(names, func(name AdvertNames) bool {
		return name.Manager == "" && !available[name.Service]
	})
}

// A recovered manager and an orphaned service may belong to the same
// declaration. Keep both until the declaration or a saved pair resolves it.
func requiresAdvertBindingRepair(manager, dir string, names, pairs []AdvertNames) bool {
	return advertBindingOpen(manager, names, pairs) && declared.AdvertBinding(dir, manager) == ""
}

// repairedAdvertService returns the orphaned service that a binding which
// needed repair now names, so a removal withdraws the whole pair.
func repairedAdvertService(manager, dir string, names, pairs []AdvertNames) string {
	if !advertBindingOpen(manager, names, pairs) {
		return ""
	}
	for _, pair := range BindRefusedAdvertNames(dir, slices.Clone(names)) {
		if pair.Manager == manager && pair.Service != "" && slices.Contains(names, AdvertNames{Service: pair.Service}) {
			return pair.Service
		}
	}
	return ""
}

func advertBindingOpen(manager string, names, pairs []AdvertNames) bool {
	return !slices.ContainsFunc(pairs, func(pair AdvertNames) bool { return pair.Manager == manager && pair.Service != "" }) &&
		slices.ContainsFunc(names, func(pair AdvertNames) bool { return pair.Manager == manager }) &&
		slices.ContainsFunc(names, func(pair AdvertNames) bool { return pair.Manager == "" && pair.Service != "" })
}
