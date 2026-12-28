package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

type operationalSetting struct{ value, below, above string }

// TestOperationalSettingsSurfaces uses the TOML schema to enumerate the
// operational leaves. The range table supplies values, while the schema list
// makes a newly added leaf fail until it has a surface row.
func TestOperationalSettingsSurfaces(t *testing.T) {
	ranges := map[string]operationalSetting{
		siteConfigKey:               {`"off"`, `"maybe"`, `""`},
		siteConfigSitesKey:          {`["site.example"]`, `["Site.example"]`, `["site.example","site.example"]`},
		"gateway.ip_tls":            {`""`, `"acme"`, `"auto"`},
		"gateway.ip_acme_directory": {`"https://ca.example/directory"`, `""`, `"http://ca.example/directory"`},
		"gateway.ip_acme_profile":   {`"test-profile_2"`, `""`, `"ShortLived"`},

		"gateway.api_ips":   {`["89.144.47.58", "2a0f:85c1:b73:5dd::a"]`, `["10.0.0.1"]`, `["8.8.8.8", "8.8.4.4", "1.1.1.1", "1.0.0.1", "9.9.9.9"]`},
		"bsv.default_seeds": {`false`, "", ""}, "bsv.dial_timeout": {`"2s"`, `"999ms"`, `"61s"`}, "bsv.read_timeout": {`"6s"`, `"4s"`, `"601s"`}, "bsv.large_tx_read_timeout": {`"20s"`, `"9s"`, `"1801s"`}, "bsv.write_timeout": {`"2s"`, `"999ms"`, `"121s"`}, "bsv.header_peer_timeout": {`"2s"`, `"999ms"`, `"121s"`},
		"gateway.txt_rate_per_sec": {`0.2`, `0.09`, `1001`}, "gateway.txt_rate_burst": {`2`, `0`, `10001`}, "gateway.site_rate_per_sec": {`0.2`, `0.09`, `10001`}, "gateway.site_rate_burst": {`2`, `0`, `100001`}, "gateway.txt_lookup_timeout": {`"1s"`, `"499ms"`, `"31s"`}, "gateway.txt_negative_ttl": {`"2s"`, `"999ms"`, `"25h"`}, "gateway.txt_cache_entries": {`101`, `99`, `1000001`}, "gateway.scope_scan_timeout": {`"6s"`, `"4s"`, `"11m"`}, "gateway.scope_retry_ttl": {`"6s"`, `"4s"`, `"61m"`}, "gateway.scope_max_depth": {`5`, `0`, `17`}, "gateway.scope_max_outpoints": {`2001`, `99`, `200001`}, "gateway.scope_max_bytes": {`33554433`, `1048575`, `1073741825`}, "gateway.index_max_origins": {`2`, `0`, `100001`}, "gateway.index_max_outpoints": {`1001`, `999`, `10000001`}, "gateway.index_poll_interval": {`"6s"`, `"4s"`, `"61m"`}, "gateway.registration_per_identity": {`2`, `0`, `1001`}, "gateway.registration_total": {`2`, `0`, `1000001`},
		"content.isolated_host": {`"content.example"`, `"https://content.example"`, `"Content.example"`}, "content.cache_ttl": {`"2h"`, `"59s"`, `"721h"`}, "content.fetch_timeout": {`"2s"`, `"999ms"`, `"121s"`}, "content.track_interval": {`"6s"`, `"4s"`, `"61m"`}, "content.track_retry_max": {`"2m"`, `"59s"`, `"25h"`}, "content.credential_cache_ttl": {`"2m"`, `"59s"`, `"25h"`},
		"mesh.bond_cache_ttl": {`"2m"`, `"59s"`, `"25h"`}, "mesh.bond_request_timeout": {`"2s"`, `"999ms"`, `"61s"`},
		"spent.request_gap": {`"200ms"`, `"99ms"`, `"61s"`}, "spent.backoff_max": {`"6s"`, `"4s"`, `"61m"`}, "spent.request_timeout": {`"2s"`, `"999ms"`, `"121s"`}, "spent.unconfirmed_ttl": {`"6s"`, `"4s"`, `"61m"`},
		"broadcast.request_timeout": {`"2s"`, `"999ms"`, `"301s"`}, "broadcast.walk_timeout": {`"6s"`, `"4s"`, `"11m"`}, "broadcast.cooldown": {`"0s"`, `"-1s"`, `"61m"`},
		"api.sse_heartbeat": {`"6s"`, `"4s"`, `"301s"`}, "api.proof_refresh_interval": {`"11s"`, `"9s"`, `"61m"`},
		"api.brc31_certificate_wait": {`"2s"`, `"999ms"`, `"31s"`}, "api.brc31_pending_session_ttl": {`"2m"`, `"59s"`, `"61m"`}, "api.brc31_max_sessions": {`2000`, `999`, `1000001`}, "api.brc31_max_sessions_per_source": {`200`, `99`, `100001`}, "api.brc31_max_sessions_per_identity": {`20`, `9`, `100001`},
	}
	for _, source := range []string{"whatsonchain", "bananablocks", "bitails"} {
		prefix := "content_sources." + source + "."
		ranges[prefix+"rate_per_sec"] = operationalSetting{`0.2`, `0.09`, `1001`}
		ranges[prefix+"burst"] = operationalSetting{`2`, `0`, `10001`}
		ranges[prefix+"request_timeout"] = operationalSetting{`"2s"`, `"999ms"`, `"121s"`}
		ranges[prefix+"cooldown_min"] = operationalSetting{`"2s"`, `"999ms"`, `"61m"`}
		ranges[prefix+"cooldown_max"] = operationalSetting{`"2h"`, `"999ms"`, `"25h"`}
	}

	keys := operationalSchemaKeys(t, ranges)
	if !reflect.DeepEqual(keys, sortedOperationalRangeKeys(ranges)) {
		t.Fatalf("operational range rows do not match schema\nschema: %v\nrows: %v", keys, sortedOperationalRangeKeys(ranges))
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			r := ranges[key]
			for _, surface := range []struct {
				name string
				set  func(*testing.T, string, string) error
			}{
				{"config set", setThroughConfigStore}, {"install", setThroughInstall}, {"admin patch", setThroughAdminPatch},
			} {
				t.Run(surface.name, func(t *testing.T) {
					if err := surface.set(t, key, r.value); err != nil {
						t.Fatalf("set %s: %v", key, err)
					}
					for _, invalid := range []string{r.below, r.above} {
						if invalid == "" {
							continue
						}
						err := surface.set(t, key, invalid)
						if err == nil || !strings.Contains(err.Error(), key) {
							t.Fatalf("%s=%s error = %v, want key", key, invalid, err)
						}
					}
				})
			}
		})
	}
}

func TestContentIsolatedHostLengthThroughConfigSet(t *testing.T) {
	host := func(length int) string {
		return strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", length-128)
	}
	if err := setThroughConfigStore(t, "content.isolated_host", fmt.Sprintf("%q", host(189))); err != nil {
		t.Fatalf("189-byte parent refused: %v", err)
	}
	if err := setThroughConfigStore(t, "content.isolated_host", fmt.Sprintf("%q", host(190))); err == nil || !strings.Contains(err.Error(), "content.isolated_host") {
		t.Fatalf("190-byte parent error = %v", err)
	}
}

func TestLegacyFixedPayeeSettingUsesEverySurface(t *testing.T) {
	const key, value = "payment.legacy_fixed_payee", "false"
	for _, surface := range []struct {
		name string
		set  func(*testing.T, string, string) error
	}{
		{"config set", setThroughConfigStore},
		{"install", setThroughInstall},
		{"admin patch", setThroughAdminPatch},
	} {
		t.Run(surface.name, func(t *testing.T) {
			if err := surface.set(t, key, value); err != nil {
				t.Fatalf("set %s through %s: %v", key, surface.name, err)
			}
		})
	}
}

func TestBondSettingsUseEverySurface(t *testing.T) {
	for _, setting := range []struct{ key, value string }{
		{key: "wallet.bond_sats", value: "900"},
		{key: "bond.min_sats", value: "700"},
	} {
		for _, surface := range []struct {
			name string
			set  func(*testing.T, string, string) error
		}{
			{"config set", setThroughConfigStore},
			{"install", setThroughInstall},
			{"admin patch", setThroughAdminPatch},
		} {
			t.Run(setting.key+"/"+surface.name, func(t *testing.T) {
				if err := surface.set(t, setting.key, setting.value); err != nil {
					t.Fatalf("set %s through %s: %v", setting.key, surface.name, err)
				}
			})
		}
	}
}

func setThroughConfigStore(t *testing.T, key, value string) error {
	t.Helper()
	store, _ := operationalStore(t)
	if _, err := store.SetAssignment(key+"="+value, settings.OverlayLayer); err != nil {
		return err
	}
	return operationalValueMatches(store, key, value)
}

func setThroughInstall(t *testing.T, key, value string) error {
	t.Helper()
	_, base := operationalStore(t)
	rendered, err := applyDeployAssignments(base, []string{key + "=" + value})
	if err != nil {
		return err
	}
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte(rendered), 0640); err != nil {
		return err
	}
	store := settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) })
	return operationalValueMatches(store, key, value)
}

func setThroughAdminPatch(t *testing.T, key, value string) error {
	t.Helper()
	return setThroughAdminPatchJSON(t, key, value, value)
}

func setThroughAdminPatchJSON(t *testing.T, key, jsonValue, want string) error {
	t.Helper()
	store, _ := operationalStore(t)
	srv := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{Settings: store}})
	req := httptest.NewRequest(http.MethodPatch, "/admin/settings", strings.NewReader(fmt.Sprintf(`{"set":{%q:%s}}`, key, jsonValue)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Anvil-Auth", "token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("%s", strings.TrimSpace(rec.Body.String()))
	}
	return operationalValueMatches(store, key, want)
}

func operationalStore(t *testing.T) (*settings.Store, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0750); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("[node]\ndata_dir = %q\n[bsv]\nnodes = [\"127.0.0.1:8333\"]\n[broadcast]\nrequest_timeout = \"1s\"\n", dataDir)
	path := filepath.Join(root, "node.toml")
	if err := os.WriteFile(path, []byte(base), 0640); err != nil {
		t.Fatal(err)
	}
	return settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) }), base
}

func operationalValueMatches(store *settings.Store, key, want string) error {
	entry, err := store.Get(key)
	if err != nil {
		return err
	}
	got, err := settings.TOMLLiteral(entry.Value)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("loaded %s = %s, want %s", key, got, want)
	}
	return nil
}

// excludedOperationalSettings records schema leaves that predate this brick
// or belong to another operational surface. Every reason is intentionally
// local: a future field must be classified before this test can proceed.
var excludedOperationalSettings = map[string]string{
	"bsv.nodes":                           "header source list is outside this brick's bounded timeout settings",
	"bsv.network":                         "root-only network choice, set at install; covered by network_testnet_test.go",
	"bsv.header_sync_interval_secs":       "header synchronization cadence is outside this brick",
	"bsv.header_stale_after_secs":         "header freshness policy is outside this brick",
	"bsv.header_fallback_peers":           "trusted fallback source list is outside this brick",
	"bsv.header_fallback_disabled":        "header fallback opt-out is outside this brick",
	"bsv.header_rules_enforce":            "header validation policy is outside this brick",
	"gateway.enabled":                     "gateway mode switch is outside this brick",
	"gateway.api_host":                    "gateway routing host is outside this brick",
	"gateway.sites_file":                  "gateway site-file path is outside this brick",
	"gateway.txt_cache_ttl":               "existing positive DNS cache policy is outside this brick",
	"gateway.txt_stale_grace":             "existing DNS stale-answer policy is outside this brick",
	"gateway.root_max_age":                "existing HTTP cache policy is outside this brick",
	"gateway.content_scope":               "content visibility policy is outside this brick",
	"gateway.https_listen":                "TLS listener address is outside this brick",
	"gateway.http_listen":                 "HTTP listener address is outside this brick",
	"gateway.acme_directory":              "certificate authority endpoint is outside this brick",
	"gateway.acme_email":                  "certificate contact is outside this brick",
	"gateway.acme_accept_tos":             "certificate terms acknowledgement is outside this brick",
	"content.track_origins":               "content origin list is outside this brick",
	"content.max_tracked_origins":         "existing content capacity limit is outside this brick",
	"content.max_watched_outpoints":       "existing watched-outpoint capacity is outside this brick",
	"content.spend_poll_interval":         "existing content polling policy is outside this brick",
	"content.tip_pending_timeout":         "existing pending-tip policy is outside this brick",
	"content.tx_folder":                   "content source path is outside this brick",
	"content.tx_folder_max_bytes":         "content source size limit is outside this brick",
	"content.tx_folder_min_free_bytes":    "content source disk policy is outside this brick",
	"content.cache_max_bytes":             "content cache capacity is outside this brick",
	"content.serve":                       "content visibility mode is outside this brick",
	"content.allow_origins":               "content origin allowlist is outside this brick",
	"mesh.seeds":                          "mesh seed list is outside this brick",
	"mesh.classes.name":                   "mesh class identity is outside this brick",
	"mesh.classes.peers":                  "mesh class peer list is outside this brick",
	"mesh.classes.receive_topics":         "mesh class topic policy is outside this brick",
	"mesh.classes.send_topics":            "mesh class topic policy is outside this brick",
	"mesh.classes.send_deny_topics":       "mesh class topic policy is outside this brick",
	"mesh.classes.exposure":               "mesh class topic policy is outside this brick",
	"mesh.classes.rate_per_sec":           "mesh class rate policy is outside this brick",
	"mesh.classes.rate_burst":             "mesh class burst policy is outside this brick",
	"mesh.unlisted":                       "mesh discovery policy is outside this brick",
	"mesh.private_census":                 "anonymous node census is outside this brick",
	"mesh.peer_exchange":                  "mesh exchange switch is outside this brick",
	"mesh.advertise_url":                  "mesh advertisement endpoint is outside this brick",
	"mesh.max_exchange_peers":             "mesh exchange capacity is outside this brick",
	"mesh.closed":                         "mesh admission policy has its own settings tests",
	"mesh.allowed_peers":                  "mesh access-control list is outside this brick",
	"mesh.min_bond_sats":                  "mesh bonding policy is outside this brick",
	"mesh.bond_check_url":                 "mesh bond source is outside this brick",
	"mesh.local_pubkeys":                  "mesh local identity list is outside this brick",
	"mesh.rate_per_sec":                   "mesh envelope rate policy is outside this brick",
	"mesh.rate_burst":                     "mesh envelope burst policy is outside this brick",
	"mesh.max_peers":                      "mesh peer capacity is outside this brick",
	"mesh.connection_log_max_bytes":       "mesh connection log size cap is outside this brick",
	"spent.unspent_ttl":                   "existing confirmed-status cache policy is outside this brick",
	"spent.rate_per_min":                  "existing spent-status rate policy is outside this brick",
	"api.auth_token":                      "API credential is outside this brick",
	"api.operator_keys":                   "API authorization keys are outside this brick",
	"api.tls_cert":                        "API TLS certificate path is outside this brick",
	"api.tls_key":                         "API TLS key path is outside this brick",
	"api.rate_limit":                      "API rate policy is outside this brick",
	"api.trust_proxy":                     "proxy trust policy is outside this brick",
	"api.trust_proxy_hops":                "proxy hop policy is outside this brick",
	"api.messagebox_rate_limit":           "message rate policy is outside this brick",
	"api.messagebox_rate_burst":           "message burst policy is outside this brick",
	"api.payment_satoshis":                "default API price is outside this brick",
	"api.require_mempool":                 "deprecated API compatibility setting is outside this brick",
	"api.endpoint_prices":                 "per-route price map is outside this brick",
	"api.x402_proof_scheme":               "deprecated API compatibility setting is outside this brick",
	"api.x402_mint_burst":                 "deprecated API compatibility setting is outside this brick",
	"api.x402_mints_per_minute":           "deprecated API compatibility setting is outside this brick",
	"api.app_payments.allow_passthrough":  "application payment policy is outside this brick",
	"api.app_payments.allow_split":        "application payment policy is outside this brick",
	"api.app_payments.allow_token_gating": "application payment policy is outside this brick",
	"api.app_payments.topic_rule_signers": "application payment policy is outside this brick; it has its own CLI and tests",
	"api.app_payments.max_app_price_sats": "application payment policy is outside this brick",
	"api.explorer_origin":                 "explorer source is outside this brick",
	"api.explorer_publisher":              "catalog publisher settings have separate surface tests",
	"api.app_publishers":                  "catalog publisher settings have separate surface tests",
	"api.nonce_pool_size":                 "API nonce capacity is outside this brick",
}

func operationalSchemaKeys(t *testing.T, ranges map[string]operationalSetting) []string {
	t.Helper()
	var keys []string
	for _, section := range []struct {
		value  any
		prefix string
	}{
		{config.BSVConfig{}, "bsv"}, {config.GatewayConfig{}, "gateway"},
		{config.ContentConfig{}, "content"}, {config.MeshConfig{}, "mesh"},
		{config.SpentConfig{}, "spent"}, {config.BroadcastConfig{}, "broadcast"},
		{config.APIConfig{}, "api"}, {config.ContentSourcesConfig{}, "content_sources"},
	} {
		keys = append(keys, schemaFields(section.value, section.prefix)...)
	}
	sort.Strings(keys)
	all := make(map[string]bool, len(keys))
	operational := make([]string, 0, len(keys))
	for _, key := range keys {
		if all[key] {
			t.Fatalf("duplicate operational schema key %q", key)
		}
		all[key] = true
		_, inOperationalTable := ranges[key]
		reason, inExcludedTable := excludedOperationalSettings[key]
		switch {
		case inOperationalTable && inExcludedTable:
			t.Fatalf("schema key %q is in both tables (%s)", key, reason)
		case !inOperationalTable && !inExcludedTable:
			t.Fatalf("schema key %q is in neither operational table nor excluded list", key)
		case inOperationalTable:
			operational = append(operational, key)
		}
	}
	for key, reason := range excludedOperationalSettings {
		if reason == "" {
			t.Fatalf("excluded schema key %q has no reason", key)
		}
		if !all[key] {
			t.Fatalf("excluded schema key %q is not in an operational section", key)
		}
	}
	return operational
}

func schemaFields(v any, prefix string) []string {
	typ := reflect.TypeOf(v)
	var keys []string
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		tag := strings.Split(field.Tag.Get("toml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		key := prefix + "." + tag
		fieldType := field.Type
		if fieldType.Kind() == reflect.Struct {
			keys = append(keys, schemaFields(reflect.New(fieldType).Elem().Interface(), key)...)
			continue
		}
		if fieldType.Kind() == reflect.Slice && fieldType.Elem().Kind() == reflect.Struct {
			keys = append(keys, schemaFields(reflect.New(fieldType.Elem()).Elem().Interface(), key)...)
			continue
		}
		if fieldType.Kind() == reflect.Map && fieldType.Elem().Kind() == reflect.Struct {
			keys = append(keys, schemaFields(reflect.New(fieldType.Elem()).Elem().Interface(), key)...)
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

func sortedOperationalRangeKeys(ranges map[string]operationalSetting) []string {
	keys := make([]string, 0, len(ranges))
	for key := range ranges {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
