package config

import (
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/errclass"
)

// MaxAlertLabel is the longest ops.alert_label.
const MaxAlertLabel = 64

// ErrAlertLabel is the fixed refusal for a bad ops.alert_label. It echoes no
// value.
var ErrAlertLabel = errclass.Fixed("ops.alert_label must be 1 to 64 printable ASCII characters (0x20 to 0x7E)")

// AlertLabelIgnoredWarning is the one fixed advisory a bad ops.alert_label adds
// at load. The label is dropped and the node boots without one.
const AlertLabelIgnoredWarning = "config: ops.alert_label is not 1 to 64 printable ASCII characters; no alert label is used"

// validAlertLabel reports whether s (already trimmed, not empty) is 1 to 64
// printable ASCII characters.
func validAlertLabel(s string) bool {
	if s == "" || len(s) > MaxAlertLabel {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// AlertLabelInputValid reports whether a value sent to the settings route is an
// acceptable ops.alert_label: a string that, trimmed of spaces, is empty (no
// label) or 1 to 64 printable ASCII characters. The route checks the decoded
// string itself, because a control character with no TOML escape would
// otherwise be read as plain text.
func AlertLabelInputValid(value any) bool {
	s, ok := value.(string)
	s = strings.Trim(s, " ")
	return ok && (s == "" || validAlertLabel(s))
}

// finalizeAlertLabel trims the label (spaces only, so a stray tab or newline is
// refused rather than trimmed away) and drops a value that is not valid, with
// a warning. A bad label never refuses a load, so a hand-edited file cannot
// stop a node booting; writes through the settings routes refuse it with
// AlertLabelWriteCheck.
func finalizeAlertLabel(c *Config) {
	c.Ops.AlertLabel = strings.Trim(c.Ops.AlertLabel, " ")
	if c.Ops.AlertLabel != "" && !validAlertLabel(c.Ops.AlertLabel) {
		c.Ops.AlertLabel = ""
		c.addWarning(AlertLabelIgnoredWarning)
	}
}

// AlertLabelWriteCheck refuses a settings write that names ops.alert_label and
// leaves a label the load would ignore. effective is the parsed configuration
// the write would produce.
func AlertLabelWriteCheck(keys []string, effective any) error {
	cfg, ok := effective.(*Config)
	if !ok || !slices.Contains(keys, "ops.alert_label") {
		return nil
	}
	if slices.Contains(cfg.Warnings, AlertLabelIgnoredWarning) {
		return ErrAlertLabel
	}
	return nil
}
