package config

import (
	"errors"
	"fmt"
	"testing"
)

func parseNodeHour(t *testing.T, line string) (*Config, error) {
	t.Helper()
	return Parse([]byte("[node]\ndata_dir = \"" + t.TempDir() + "\"\n" + line + "\n"))
}

func TestSettingsRestartHourUnsetIsNilNotZero(t *testing.T) {
	cfg, err := parseNodeHour(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Node.SettingsRestartHour != nil {
		t.Fatalf("unset hour = %d, want nil (0 is midnight UTC)", *cfg.Node.SettingsRestartHour)
	}
}

func TestSettingsRestartHourAcceptsZeroThroughTwentyThree(t *testing.T) {
	for _, hour := range []int{0, 1, 12, 23} {
		cfg, err := parseNodeHour(t, fmt.Sprintf("settings_restart_hour = %d", hour))
		if err != nil {
			t.Fatalf("hour %d: %v", hour, err)
		}
		if cfg.Node.SettingsRestartHour == nil || *cfg.Node.SettingsRestartHour != hour {
			t.Fatalf("hour %d parsed as %v", hour, cfg.Node.SettingsRestartHour)
		}
	}
}

func TestSettingsRestartHourRefusesOutOfRangeWithFixedMessage(t *testing.T) {
	for _, hour := range []string{"-1", "24", "100"} {
		_, err := parseNodeHour(t, "settings_restart_hour = "+hour)
		if !errors.Is(err, ErrSettingsRestartHour) {
			t.Fatalf("hour %s: err = %v, want ErrSettingsRestartHour", hour, err)
		}
	}
	const want = "node.settings_restart_hour must be a whole number from 0 to 23 (UTC hour)"
	if ErrSettingsRestartHour.Error() != want {
		t.Fatalf("message = %q", ErrSettingsRestartHour.Error())
	}
}

func TestSettingsRestartHourRefusesNonInteger(t *testing.T) {
	for _, value := range []string{`"3"`, "3.5", "true"} {
		if _, err := parseNodeHour(t, "settings_restart_hour = "+value); err == nil {
			t.Fatalf("value %s was accepted", value)
		}
	}
}
