package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// The three side-car journal keys and the bounded advertise interval are set
// and refused alike through anvil config set, the installer's --set and
// PATCH /admin/settings.
func TestSidecarJournalSettingsUseEverySurface(t *testing.T) {
	rows := []struct {
		key, value string
		bad        []string
	}{
		{"sidecar.events_max", "5000", []string{"999", "100000001"}},
		{"sidecar.events_retention_days", "3", []string{"-1", "91"}},
		{"sidecar.events_queue", "250", []string{"99", "100001"}},
		{"overlay.advertise_interval_secs", "604800", nil},
	}
	for _, surface := range []struct {
		name string
		set  func(*testing.T, string, string) error
	}{
		{"config set", setThroughConfigStore}, {"install", setThroughInstall}, {"admin patch", setThroughAdminPatch},
	} {
		t.Run(surface.name, func(t *testing.T) {
			for _, row := range rows {
				if err := surface.set(t, row.key, row.value); err != nil {
					t.Fatalf("set %s=%s: %v", row.key, row.value, err)
				}
				for _, bad := range row.bad {
					err := surface.set(t, row.key, bad)
					if err == nil || !strings.Contains(err.Error(), row.key) {
						t.Fatalf("%s=%s error = %v, want a refusal naming the key", row.key, bad, err)
					}
				}
			}
		})
	}
}

func TestSidecarJournalSettingsApplyAfterRestartAndUnsetToDefaults(t *testing.T) {
	store, _ := operationalStore(t)
	for key, row := range map[string][2]string{
		"sidecar.events_max": {"2000", "1000000"}, "sidecar.events_retention_days": {"5", "7"}, "sidecar.events_queue": {"500", "10000"},
	} {
		set, want := row[0], row[1]
		if got := settings.Applies(key); got != settings.AppliesRestart {
			t.Fatalf("%s applies %q, want restart", key, got)
		}
		if _, err := store.SetAssignment(key+"="+set, settings.OverlayLayer); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
		if _, err := store.Unset(key, settings.OverlayLayer); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		entry, err := store.Get(key)
		if err != nil || entry.Source != settings.SourceDefault || fmt.Sprint(entry.Value) != want {
			t.Fatalf("after unset %s = %+v %v, want default %s", key, entry, err, want)
		}
	}
}

// The node's key defaults are the journal's own built-in limits.
func TestSidecarJournalKeyDefaultsEqualTheJournalLimits(t *testing.T) {
	max, retention, queue := sidecar.DefaultEventLimits()
	if config.DefaultSidecarEventsMax != max || time.Duration(config.DefaultSidecarEventsRetentionDay)*24*time.Hour != retention ||
		config.DefaultSidecarEventsQueue != queue {
		t.Fatalf("config defaults (%d, %d d, %d) differ from the journal's (%d, %s, %d)",
			config.DefaultSidecarEventsMax, config.DefaultSidecarEventsRetentionDay, config.DefaultSidecarEventsQueue, max, retention, queue)
	}
}

// The parsed keys reach the journal; unset keys leave the built-in limits.
func TestSidecarJournalKeysReachTheJournal(t *testing.T) {
	dir := t.TempDir()
	journal := sidecar.New(dir, nil).EnableControl(dir, ":65535").Journal()
	cfg, err := config.Parse([]byte("[node]\ndata_dir = \"" + dir + "\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	applyEventLimits(journal, cfg.Sidecar)
	if max, retention, queue := journal.EventLimits(); max != 1000000 || retention != 7*24*time.Hour || queue != 10000 {
		t.Fatalf("defaults reached the journal as %d %s %d", max, retention, queue)
	}
	cfg, err = config.Parse([]byte("[node]\ndata_dir = \"" + dir + "\"\n[sidecar]\nevents_max = 4000\nevents_retention_days = 2\nevents_queue = 250\n"))
	if err != nil {
		t.Fatal(err)
	}
	applyEventLimits(journal, cfg.Sidecar)
	if max, retention, queue := journal.EventLimits(); max != 4000 || retention != 48*time.Hour || queue != 250 {
		t.Fatalf("keys reached the journal as %d %s %d", max, retention, queue)
	}
}

// An out-of-range advertise interval the earlier releases loaded is still
// accepted by every surface (it is clamped with a warning, not refused).
func TestAdvertiseIntervalOutOfRangeStillSetsThroughEverySurface(t *testing.T) {
	for _, surface := range []struct {
		name string
		set  func(*testing.T, string, string) error
	}{
		{"config set", func(t *testing.T, k, v string) error {
			store, _ := operationalStore(t)
			_, err := store.SetAssignment(k+"="+v, settings.OverlayLayer)
			return err
		}},
		{"install", func(t *testing.T, k, v string) error {
			_, base := operationalStore(t)
			_, err := applyDeployAssignments(base, []string{k + "=" + v})
			return err
		}},
	} {
		t.Run(surface.name, func(t *testing.T) {
			for _, value := range []string{"-1", "604801", "1209600", "5000000000"} {
				if err := surface.set(t, "overlay.advertise_interval_secs", value); err != nil {
					t.Fatalf("%s=%s refused: %v", surface.name, value, err)
				}
			}
		})
	}
}
