package config

import (
	"fmt"
	"strings"
	"testing"
)

func parseSidecar(t *testing.T, body string) (*Config, error) {
	t.Helper()
	return Parse([]byte("[node]\ndata_dir = \"" + t.TempDir() + "\"\n" + body))
}

// With no [sidecar] key the three limits are the journal's built-in ones.
func TestSidecarEventKeysDefaultToTheFixedLimits(t *testing.T) {
	cfg, err := parseSidecar(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sidecar; got.EventsMax != 1000000 || got.EventsRetentionDays != 7 || got.EventsQueue != 10000 {
		t.Fatalf("defaults = %+v, want 1000000 / 7 / 10000", got)
	}
}

func TestSidecarEventKeysTakeValuesAndAreBoundedAtLoad(t *testing.T) {
	for _, row := range []struct {
		key      string
		low, max int
	}{
		{"events_max", 1000, 100000000},
		{"events_retention_days", 1, 90},
		{"events_queue", 100, 100000},
	} {
		for _, ok := range []int{row.low, row.max} {
			if _, err := parseSidecar(t, fmt.Sprintf("[sidecar]\n%s = %d\n", row.key, ok)); err != nil {
				t.Fatalf("%s=%d refused: %v", row.key, ok, err)
			}
		}
		for _, bad := range []int{row.low - 1, row.max + 1, -1} {
			if bad == 0 {
				continue // 0 keeps the default
			}
			_, err := parseSidecar(t, fmt.Sprintf("[sidecar]\n%s = %d\n", row.key, bad))
			if err == nil || !strings.Contains(err.Error(), "sidecar."+row.key) {
				t.Fatalf("%s=%d: err = %v, want a refusal naming the key", row.key, bad, err)
			}
		}
	}
	if cfg, err := parseSidecar(t, "[sidecar]\nevents_retention_days = 0\n"); err != nil || cfg.Sidecar.EventsRetentionDays != 7 {
		t.Fatalf("0 = %+v %v, want the default 7", cfg.Sidecar, err)
	}
	cfg, err := parseSidecar(t, "[sidecar]\nevents_max = 5000\nevents_retention_days = 2\nevents_queue = 300\n")
	if err != nil || cfg.Sidecar.EventsMax != 5000 || cfg.Sidecar.EventsRetentionDays != 2 || cfg.Sidecar.EventsQueue != 300 {
		t.Fatalf("values = %+v %v", cfg.Sidecar, err)
	}
}

// 2*interval overflows time.Duration at 4,611,686,019 s, so the interval is
// bounded to seven days. Nothing the earlier releases loaded is refused: a
// value above the bound is clamped and a negative one takes the default, each
// with one fixed warning, from the node TOML and from the settings overlay.
var advertiseIntervalRows = []struct {
	value   int
	want    int
	warning string
}{
	{0, 0, ""}, {1, 1, ""}, {1800, 1800, ""}, {604800, 604800, ""},
	{-1, 1800, AdvertiseIntervalResetWarning},
	{604801, 604800, AdvertiseIntervalClampedWarning},
	{1209600, 604800, AdvertiseIntervalClampedWarning},
	{4611686019, 604800, AdvertiseIntervalClampedWarning},
	{5000000000, 604800, AdvertiseIntervalClampedWarning},
}

func hasWarning(cfg *Config, want string) bool {
	for _, warning := range cfg.Warnings {
		if warning == want {
			return true
		}
	}
	return false
}

func TestAdvertiseIntervalDefaultAndEveryValueLoads(t *testing.T) {
	cfg, err := parseSidecar(t, "")
	if err != nil || cfg.Overlay.AdvertiseIntervalSecs != 1800 {
		t.Fatalf("default = %d %v, want 1800", cfg.Overlay.AdvertiseIntervalSecs, err)
	}
	for _, row := range advertiseIntervalRows {
		cfg, err := parseSidecar(t, fmt.Sprintf("[overlay]\nadvertise_interval_secs = %d\n", row.value))
		if err != nil {
			t.Fatalf("advertise_interval_secs=%d refused: %v", row.value, err)
		}
		if cfg.Overlay.AdvertiseIntervalSecs != row.want {
			t.Fatalf("advertise_interval_secs=%d effective %d, want %d", row.value, cfg.Overlay.AdvertiseIntervalSecs, row.want)
		}
		for _, warning := range []string{AdvertiseIntervalClampedWarning, AdvertiseIntervalResetWarning} {
			if got, want := hasWarning(cfg, warning), warning == row.warning; got != want {
				t.Fatalf("advertise_interval_secs=%d warning %q present=%v, want %v", row.value, warning, got, want)
			}
		}
		for _, warning := range cfg.Warnings {
			if strings.Contains(warning, fmt.Sprint(row.value)) && row.value > 1800 && row.value != 604800 {
				t.Fatalf("warning %q repeats the value", warning)
			}
		}
	}
}

// The same values in the settings overlay keep the overlay: the rest of its
// overrides still apply and no "ignored overlay" warning appears.
func TestAdvertiseIntervalInSettingsOverlayKeepsTheOverlay(t *testing.T) {
	for _, row := range advertiseIntervalRows {
		overlay := fmt.Sprintf("[overlay]\nadvertise_interval_secs = %d\n\n[content]\nserve = \"all\"\n", row.value)
		cfg, err := Load(writeSettingsFixture(t, "\n[content]\nserve = \"off\"\n", overlay))
		if err != nil {
			t.Fatalf("overlay advertise_interval_secs=%d: %v", row.value, err)
		}
		if cfg.Overlay.AdvertiseIntervalSecs != row.want || cfg.Content.Serve != "all" {
			t.Fatalf("overlay %d: interval %d serve %q, want %d and the overlay's \"all\"", row.value, cfg.Overlay.AdvertiseIntervalSecs, cfg.Content.Serve, row.want)
		}
		for _, warning := range cfg.Warnings {
			if strings.Contains(warning, "settings.toml") {
				t.Fatalf("overlay %d was dropped: %q", row.value, warning)
			}
		}
		if row.warning != "" && !hasWarning(cfg, row.warning) {
			t.Fatalf("overlay %d: warning %q missing in %v", row.value, row.warning, cfg.Warnings)
		}
	}
}
