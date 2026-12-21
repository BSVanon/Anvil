package sidecar

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
)

var ErrSavedDecisionBindings = errors.New("sidecar saved decision bindings unavailable")

func IsRegistryRejection(err error) bool {
	var bindingErr *BindingError
	return errors.Is(err, errRegistry) || errors.As(err, &bindingErr)
}

func (r *Registry) decisionBindingsPath() string {
	return filepath.Join(filepath.Dir(r.path), "sidecar-decision-bindings.json")
}

func decisionBindingNames(entries []Entry) [bindingKinds][]string {
	var saved Entry
	for _, entry := range entries {
		saved.LookupServices = append(saved.LookupServices, entry.LookupServices...)
		saved.AdmissionTopics = append(saved.AdmissionTopics, entry.AdmissionTopics...)
	}
	return saved.bindingNames()
}

func entryWithBindings(names [bindingKinds][]string) Entry {
	return Entry{LookupServices: names[lookupBinding], AdmissionTopics: names[admissionBinding]}
}

func hasBindingNames(names [bindingKinds][]string) bool {
	return len(names[lookupBinding])+len(names[admissionBinding]) != 0
}

func (r *Registry) persistDecisionBindings(entries []Entry, resolvedIntent bool) (bool, error) {
	names := decisionBindingNames(entries)
	bound := hasBindingNames(names)
	path := r.decisionBindingsPath()
	if _, err := os.Lstat(path); bound || !errors.Is(err, os.ErrNotExist) {
		if err := writeJSON(path, names); err != nil {
			return false, ErrSavedDecisionBindings
		}
	}
	// Keep the binding snapshot in the intent until its replacement is durable.
	if resolvedIntent && os.Remove(keyIntentPath(r.path)) != nil {
		return bound, errSecrets
	}
	return bound, nil
}

func (r *Registry) restoreDecisionBindings() error {
	intent, err := readKeyIntent(r.path)
	if err != nil {
		r.pauseUnconfirmed()
		names, savedErr := r.readSavedDecisionBindings()
		if savedErr != nil {
			// Neither file can identify which declarations need to stay paused.
			for kind, declared := range [bindingKinds]map[string]bool{r.catalog.LookupServices, r.catalog.AdmissionTopics} {
				for name, hosted := range declared {
					if hosted {
						names[kind] = append(names[kind], name)
					}
				}
			}
		}
		r.retainDecisionBindings(&names)
		return ErrSavedDecisionBindings
	}
	old := r.bindings.Load()
	var names [bindingKinds][]string
	if old == nil {
		names, err = r.readSavedDecisionBindings()
		if err != nil && intent.Bindings == nil && intent.PreviousBindings == nil {
			return err
		}
	}
	// Keep both policies until an authoritative snapshot can be read again.
	r.retainDecisionBindings(&names, intent.PreviousBindings, intent.Bindings)
	if old == nil && r.HasDecisionBindings() {
		r.logger.Warn("sidecar registry unavailable; saved decision bindings are in force until a valid registry loads")
	}
	return nil
}

func (r *Registry) retainDecisionBindings(policies ...*[bindingKinds][]string) {
	old := r.bindings.Load()
	var next *decisionBindings
	for _, names := range policies {
		if names == nil {
			continue
		}
		for kind, bindings := range *names {
			for _, name := range bindings {
				if old != nil && old[kind][name] != nil {
					continue
				}
				if next == nil {
					next = new(decisionBindings)
					if old != nil {
						for kind, bindings := range *old {
							next[kind] = maps.Clone(bindings)
						}
					}
				}
				if next[kind] == nil {
					next[kind] = make(map[string]*decisionBinding)
				}
				next[kind][name] = &decisionBinding{}
			}
		}
	}
	if next != nil {
		r.bindings.Store(next)
	}
}

func (r *Registry) readSavedDecisionBindings() ([bindingKinds][]string, error) {
	var names [bindingKinds][]string
	var slots []json.RawMessage
	stamp, err := readJSON(r.decisionBindingsPath(), &slots, false)
	if err != nil || stamp != (fileStamp{}) && len(slots) != int(bindingKinds) {
		return names, ErrSavedDecisionBindings
	}
	if stamp == (fileStamp{}) {
		return names, nil
	}
	for i, slot := range slots {
		// A null slot is the writer's representation of an empty list.
		// A null element within a list is not a binding name.
		var values []*string
		if err := json.Unmarshal(slot, &values); err != nil {
			return [bindingKinds][]string{}, ErrSavedDecisionBindings
		}
		seen := make(map[string]bool, len(values))
		for _, name := range values {
			if name == nil || seen[*name] {
				return [bindingKinds][]string{}, ErrSavedDecisionBindings
			}
			seen[*name] = true
			names[i] = append(names[i], *name)
		}
	}
	if err := entryWithBindings(names).validateBindingNames(); err != nil {
		return [bindingKinds][]string{}, ErrSavedDecisionBindings
	}
	return names, nil
}

func (r *Registry) rejectDecisionReload(stamp fileStamp, cause error) error {
	var bindingErr *BindingError
	bindingRejected := errors.As(cause, &bindingErr)
	if r.stamp == (fileStamp{}) && r.warning == "" && !r.HasDecisionBindings() {
		if err := r.restoreDecisionBindings(); err != nil {
			return err
		}
		if r.HasDecisionBindings() && !bindingRejected {
			r.stamp, r.warning = stamp, registryWarning
			return cause
		}
	}
	if bindingRejected && !r.pending {
		if r.stamp != stamp || r.warning != registryWarning {
			r.logger.Warn("sidecar decision binding refused", "reason", bindingErr.OperatorReason())
			r.stamp, r.warning = stamp, registryWarning
		}
		return cause
	}
	if r.HasDecisionBindings() || r.pending {
		r.pauseUnconfirmed()
		r.record(stamp, registryWarning)
	} else {
		r.publishReload(nil, stamp, registryWarning)
	}
	return cause
}

func (r *Registry) acceptDecisionReload(entries []Entry, stamp fileStamp, resolvedIntent bool, cause error) error {
	bound, err := r.persistDecisionBindings(entries, resolvedIntent)
	if err != nil {
		r.replaceUnavailable(entries, blockAllRegistrations)
		err = r.rejectDecisionReload(stamp, err)
		r.pending = true
		return err
	}
	switch {
	case cause == nil:
		r.publishReload(entries, stamp, "")
	case bound || r.pending:
		// A valid startup policy applies even when signing is unavailable.
		r.replaceUnavailable(entries, blockAllRegistrations)
		r.record(stamp, secretsWarning)
	default:
		r.publishReload(entries, stamp, secretsWarning)
	}
	return cause
}
