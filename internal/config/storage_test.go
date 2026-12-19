package config

import (
	"reflect"
	"strings"
	"testing"
)

// Storage is off by default, with no cap, a 5 GiB floor, a 1 GiB object
// limit and retention from an hour to a year.
func TestStorageDefaults(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	want := StorageConfig{
		Enabled: false, MaxBytes: 0, MinFreeBytes: 5 << 30, MaxObjectBytes: 1 << 30,
		MinRetentionMinutes: 60, MaxRetentionMinutes: 525600, UploadWindowMinutes: 60,
		PricePerGBMonthSats: 100000, Allow: AllowOpen,
	}
	if !reflect.DeepEqual(cfg.Storage, want) {
		t.Fatalf("storage defaults = %+v, want %+v", cfg.Storage, want)
	}
}

func TestStorageSettingsParseAndValidate(t *testing.T) {
	cfg, err := Parse([]byte("[storage]\nenabled = true\ndraining = true\nmax_bytes = 1073741824\nmin_free_bytes = 0\n" +
		"max_object_bytes = 4096\nmin_retention_minutes = 5\nmax_retention_minutes = 5\nupload_window_minutes = 10\n" +
		"price_per_gb_month_sats = 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := StorageConfig{Allow: AllowOpen, Enabled: true, Draining: true, MaxBytes: 1 << 30, MinFreeBytes: 0, MaxObjectBytes: 4096, MinRetentionMinutes: 5, MaxRetentionMinutes: 5, UploadWindowMinutes: 10}
	if !reflect.DeepEqual(cfg.Storage, want) {
		t.Fatalf("storage = %+v, want %+v", cfg.Storage, want)
	}
	for _, tc := range []struct{ doc, wantErr string }{
		{"enabled = true", "storage.max_bytes must be set"},
		{"enabled = true\nmax_bytes = 0", "storage.max_bytes must be set"},
		{"max_bytes = -1", "storage.max_bytes"},
		{"max_bytes = 1125899906842625", "storage.max_bytes"}, // 1 PiB + 1
		{"min_free_bytes = -1", "storage.min_free_bytes"},
		{"max_object_bytes = 0", "storage.max_object_bytes"},
		{"min_retention_minutes = 0", "storage.min_retention_minutes"},
		{"max_retention_minutes = 0", "storage.max_retention_minutes"},
		{"max_retention_minutes = 5256001", "storage.max_retention_minutes"},
		{"upload_window_minutes = 0", "storage.upload_window_minutes"},
		{"min_retention_minutes = 100\nmax_retention_minutes = 99", "must not exceed"},
		{"price_per_gb_month_sats = -1", "storage.price_per_gb_month_sats"},
		{"price_per_gb_month_sats = 2100000000000001", "storage.price_per_gb_month_sats"}, // above all satoshis
	} {
		_, err := Parse([]byte("[storage]\n" + tc.doc + "\n"))
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%q: err %v, want %q", tc.doc, err, tc.wantErr)
		}
	}
	// A cap with storage off is accepted: nothing is stored until it is on.
	if _, err := Parse([]byte("[storage]\nmax_bytes = 1048576\n")); err != nil {
		t.Fatalf("cap with storage off: %v", err)
	}
}

func TestLegacyEnabledStorageWithoutPublicURLStillParses(t *testing.T) {
	cfg, err := Parse([]byte("[storage]\nenabled = true\nmax_bytes = 1048576\n"))
	if err != nil || !cfg.Storage.Enabled || cfg.Node.PublicURL != "" {
		t.Fatalf("legacy storage config = %+v, %v", cfg, err)
	}
}
