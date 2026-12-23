package settings_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

const opsWebhookSecret = "https://relay.example/hook/webhook-token-sentinel?k=query-sentinel"

var opsSecretParts = []string{"webhook-token-sentinel", "query-sentinel", "relay.example"}

func TestOpsURLKeyIsSecretAndRedactedInShow(t *testing.T) {
	found := false
	for _, key := range settings.KnownKeys(config.Config{}) {
		if key.Name == "ops.alert_webhook_url" {
			found = true
			if !key.Secret {
				t.Fatalf("%s must be a secret key", key.Name)
			}
		}
		if strings.HasPrefix(key.Name, "ops.heartbeat") {
			t.Fatalf("the removed %s is still a known key", key.Name)
		}
	}
	if !found {
		t.Fatal("ops.alert_webhook_url is not a known key")
	}
	store, _, _ := newStore(t, "[ops]\nalert_webhook_url = '"+opsWebhookSecret+"'\n")
	entries, err := store.Show()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range opsSecretParts {
		if strings.Contains(string(encoded), part) {
			t.Fatalf("show leaked %q: %s", part, encoded)
		}
	}
	values := map[string]any{}
	for _, entry := range entries {
		values[entry.Key] = entry.Value
	}
	if values["ops.alert_webhook_url"] != "<set>" {
		t.Fatalf("ops.alert_webhook_url shows %v, want <set>", values["ops.alert_webhook_url"])
	}
	got, err := store.Get("ops.alert_webhook_url")
	if err != nil || got.Value != "<set>" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
}

func TestOpsKeyAppliesOnRestartAndRefusalsNameNoValue(t *testing.T) {
	if settings.Applies("ops.alert_webhook_url") != settings.AppliesRestart {
		t.Fatalf("ops.alert_webhook_url applies %s, want restart", settings.Applies("ops.alert_webhook_url"))
	}
	store, _, _ := newStore(t, "")
	_, err := store.SetAssignment("ops.alert_webhook_url=http://monitor.example/webhook-token-sentinel", settings.OverlayLayer)
	if err == nil {
		t.Fatal("a plain-http webhook URL was accepted")
	}
	for _, part := range append(opsSecretParts, "monitor.example") {
		if strings.Contains(err.Error(), part) {
			t.Fatalf("the refusal repeats %q: %v", part, err)
		}
	}
	for _, removed := range []string{"ops.heartbeat_url", "ops.heartbeat_fail_url", "ops.heartbeat_interval"} {
		if _, err := store.SetAssignment(removed+"=https://monitor.example/x", settings.OverlayLayer); err == nil {
			t.Fatalf("the removed key %s was accepted", removed)
		}
	}
}
