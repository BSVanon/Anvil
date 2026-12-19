package main

import (
	"fmt"
	"io"
	"strings"
)

// infoFeature is one row of the features section of GET /admin/node: the
// feature, whether it is on, the key that controls it, and where that key's
// value came from (default, config_file or runtime_override).
type infoFeature struct {
	Name           string `json:"name"`
	Summary        string `json:"summary"`
	On             bool   `json:"on"`
	Key            string `json:"key"`
	Source         string `json:"source"`
	Public         bool   `json:"public"`
	PendingRestart bool   `json:"pending_restart,omitempty"`
}

func dash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

// writeFeaturesText prints the on/off view as aligned columns.
func writeFeaturesText(w io.Writer, features []infoFeature) {
	if len(features) == 0 {
		return
	}
	nameWidth, keyWidth := len("FEATURE"), len("KEY")
	for _, f := range features {
		nameWidth = max(nameWidth, len(f.Name))
		keyWidth = max(keyWidth, len(dash(f.Key)))
	}
	_, _ = fmt.Fprintln(w, "Features:")
	_, _ = fmt.Fprintf(w, "  %-*s  %-3s  %-*s  %s\n", nameWidth, "FEATURE", "ON", keyWidth, "KEY", "SET BY")
	for _, f := range features {
		state := "off"
		if f.On {
			state = "on"
		}
		source := strings.ReplaceAll(dash(f.Source), "_", " ")
		if f.PendingRestart {
			source += " (pending restart)"
		}
		_, _ = fmt.Fprintf(w, "  %-*s  %-3s  %-*s  %s\n", nameWidth, f.Name, state, keyWidth, dash(f.Key), source)
	}
}
