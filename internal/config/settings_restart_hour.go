package config

import "github.com/BSVanon/Anvil/internal/errclass"

// ErrSettingsRestartHour is the fixed refusal for an out-of-range
// node.settings_restart_hour. It names no value, so it is safe to show to any
// operator surface.
var ErrSettingsRestartHour = errclass.Fixed("node.settings_restart_hour must be a whole number from 0 to 23 (UTC hour)")

// validateSettingsRestartHour accepts an unset hour (the node never restarts
// itself) or an integer 0-23. 0 is midnight UTC, so unset is nil, never 0.
func validateSettingsRestartHour(hour *int) error {
	if hour != nil && (*hour < 0 || *hour > 23) {
		return ErrSettingsRestartHour
	}
	return nil
}
