package doctor

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

const SidecarStateID = "sidecar.state_file"

// IsNamedSidecarID reports whether an ID includes a configured side-car name.
func IsNamedSidecarID(id string) bool {
	name, ok := strings.CutPrefix(id, "sidecar.")
	return ok && id != SidecarStateID && sidecar.ValidName(name)
}

func sidecarDefinition(id string) (Definition, bool) {
	if id == SidecarStateID {
		return check("sidecar", id, "side-car state can be read and loaded", "warn when side-car state is unavailable",
			enumField("reason", sidecar.StateUnreadable, sidecar.StateDamaged, sidecar.StateMissing, sidecar.StateMigration, sidecar.StateLock),
			FieldSchema{Name: "unavailable_bindings", Type: FieldStringArray},
			FieldSchema{Name: "unavailable_binding_count", Type: FieldInteger},
			boolField("all_data_topics_held")), true
	}
	if !IsNamedSidecarID(id) {
		return Definition{}, false
	}
	return check("sidecar", id, "the side-car is configured", "warn when unhealthy, a binding is unavailable, or headers were dropped",
		enumField("health", "healthy", "unhealthy", "unreachable"),
		enumField("last_error", "unavailable", "timeout", "http_status", "connection"),
		FieldSchema{Name: "unavailable_bindings", Type: FieldStringArray},
		FieldSchema{Name: "dropped_headers", Type: FieldStringArray}), true
}

func sidecarResults(diagnostics []sidecar.Diagnostic, stateCode string, held sidecar.HeldEnvelopeTopics, variants []secretVariant) []Result {
	var results []Result
	if stateCode != "" {
		if safe, ok := sanitizeResult(sidecarStateResult(stateCode, held), variants); ok {
			results = append(results, safe)
		}
	}
	for _, d := range diagnostics {
		result := Result{ID: "sidecar." + d.Name, Status: StatusOK, Fields: map[string]any{"health": d.Health}}
		if d.Health != "healthy" || len(d.UnavailableBindings) != 0 || len(d.DroppedHeaders) != 0 {
			result.Status = StatusWarn
		}
		if d.LastError != "" {
			result.Fields["last_error"] = d.LastError
		}
		if len(d.UnavailableBindings) != 0 {
			result.Fields["unavailable_bindings"] = d.UnavailableBindings
		}
		if len(d.DroppedHeaders) != 0 {
			result.Fields["dropped_headers"] = d.DroppedHeaders
		}
		if safe, ok := sanitizeResult(result, variants); ok {
			results = append(results, safe)
		}
	}
	return results
}

func safeStringArray(values []string) ([]string, bool) {
	result := make([]string, 0, len(values))
	for _, value := range values {
		safe, ok := safeString(value)
		if !ok {
			return nil, false
		}
		result = append(result, safe)
	}
	return result, true
}

// sidecarStateResult names the envelope topics held, listing those whose
// names are safe labels and counting all of them. When the state's marker
// could not name them, every data topic is held until the operator repairs it.
func sidecarStateResult(code string, held sidecar.HeldEnvelopeTopics) Result {
	result := Result{ID: SidecarStateID, Status: StatusWarn, Summary: "side-car state unavailable",
		Fields: map[string]any{"reason": code}}
	if held.All {
		result.Fields["all_data_topics_held"] = true
	}
	paused := held.Topics
	if len(paused) != 0 {
		var named []string
		for _, topic := range paused {
			if safe, ok := safeString(topic); ok && safe == topic {
				named = append(named, topic)
			}
		}
		if len(named) != 0 {
			result.Fields["unavailable_bindings"] = named
		}
		result.Fields["unavailable_binding_count"] = len(paused)
	}
	return result
}
