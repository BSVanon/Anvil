package config

import (
	"strings"
	"testing"
)

func TestPushDefaults(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Push
	if !p.Enabled || p.CoalesceSeconds != 30 || p.MaxDevicesPerOwner != 10 || p.MaxSubscriptions != 10000 {
		t.Fatalf("defaults = %+v", p)
	}
}

func TestPushSettingsAndBounds(t *testing.T) {
	doc := "[push]\nenabled = false\ncoalesce_seconds = 5\nmax_devices_per_owner = 2\nmax_subscriptions = 50\n"
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Push
	if p.Enabled || p.CoalesceSeconds != 5 || p.MaxDevicesPerOwner != 2 || p.MaxSubscriptions != 50 {
		t.Fatalf("parsed = %+v", p)
	}
	for _, bad := range []string{
		"coalesce_seconds = 0", "coalesce_seconds = 86401", "max_devices_per_owner = 0",
		"max_devices_per_owner = 1001", "max_subscriptions = 0", "max_subscriptions = 10000001",
	} {
		_, err := Parse([]byte("[push]\n" + bad))
		if err == nil || !strings.Contains(err.Error(), "push.") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}
