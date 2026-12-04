package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// serviceToggles turns each public service on or off in a test server. A new
// registered public service must add its toggle here; the parity test fails
// until it does.
var serviceToggles = map[string]func(t *testing.T, s *Server, on bool){
	"broadcast": func(t *testing.T, s *Server, on bool) {
		s.broadcaster = nil
		if on {
			s.broadcaster = txrelay.NewBroadcaster(txrelay.NewMempool(), nil, slog.Default())
		}
	},
	"data_feeds": func(t *testing.T, s *Server, on bool) {
		s.envelopeStore = nil
		if on {
			store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			s.envelopeStore = store
		}
	},
	"overlay_topics": func(t *testing.T, s *Server, on bool) { s.admin.cfg.TopicsEnabled = on },
	"messagebox": func(t *testing.T, s *Server, on bool) {
		s.msgStore = nil
		if on {
			store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 86400})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			s.msgStore = store
		}
	},
	"content": func(t *testing.T, s *Server, on bool) {
		mode := content.ServeOff
		if on {
			mode = content.ServeAll
		}
		s.contentServer.SetServePolicy(mode, nil)
	},
	"mempool_watch": func(t *testing.T, s *Server, on bool) {
		s.watcher = nil
		if on {
			s.watcher = &mempool.Watcher{}
		}
	},
	"payments": func(t *testing.T, s *Server, on bool) {
		s.paymentGate = nil
		if on {
			s.paymentGate = NewPaymentGate(PaymentGateConfig{PriceSats: 5, PayeeScriptHex: testPayeeScript(t)})
		}
	},
	"web_push": func(t *testing.T, s *Server, on bool) {
		s.SetPush(nil)
		if on {
			if s.msgStore == nil {
				s.msgStore = newQueueTestMsgStore(t)
			}
			store, err := push.Open(t.TempDir(), push.Limits{MaxPerOwner: 10, MaxTotal: 100})
			if err != nil {
				t.Fatal(err)
			}
			hub := push.NewHub(store, push.Options{Window: time.Hour})
			t.Cleanup(func() { _ = hub.Close() })
			s.SetPush(hub)
		}
	},
	"owner_relay": func(t *testing.T, s *Server, on bool) {
		// The route is mounted only with the node wallet's BRC-31 routes.
		s.SetRelay(nil)
		s.messageboxBRC31 = on
		if on {
			s.SetRelay(relay.New(relay.Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60}))
		}
	},
	"queues": func(t *testing.T, s *Server, on bool) {
		s.SetQueues(nil)
		if on {
			s.msgStore = newQueueTestMsgStore(t)
			s.SetQueues(newQueueTestStore(t, capbox.Options{}))
		}
	},
	"ohttp_gateway": func(t *testing.T, s *Server, on bool) {
		s.SetOHTTP(nil, 1<<20, 1<<20, 64, 10)
		if on {
			gateway, err := ohttpgateway.Open(t.TempDir(), ohttpgateway.Options{Grace: time.Hour, PerMinute: 600})
			if err != nil {
				t.Fatal(err)
			}
			s.SetOHTTP(gateway, 1<<20, 1<<20, 64, 10)
		}
	},
}

func manifestServices(t *testing.T, s *Server) map[string]map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/anvil", nil))
	var body struct {
		Services map[string]map[string]any `json:"services"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Services
}

func featureByName(lines []FeatureLine) map[string]FeatureLine {
	out := map[string]FeatureLine{}
	for _, line := range lines {
		out[line.Name] = line
	}
	return out
}

// Each public service reports the same on/off state in the manifest, in the
// features view and from its own entry, with the server on and off.
func TestServiceRegistryOnOffParity(t *testing.T) {
	for _, def := range registeredServices() {
		if !def.Public {
			continue
		}
		toggle, ok := serviceToggles[def.Name]
		if !ok {
			t.Errorf("public service %q has no on/off toggle in this test", def.Name)
			continue
		}
		for _, on := range []bool{true, false} {
			srv := testServer(t)
			toggle(t, srv, on)
			entry, listed := manifestServices(t, srv)[def.Name]
			if !listed || entry["enabled"] != on {
				t.Errorf("%s on=%v: manifest entry = %v (listed %v)", def.Name, on, entry, listed)
			}
			line, listed := featureByName(srv.features())[def.Name]
			if !listed || line.On != on || !line.Public {
				t.Errorf("%s on=%v: features line = %+v (listed %v)", def.Name, on, line, listed)
			}
			if got := def.On(&FeatureEnv{Srv: srv}); got != on {
				t.Errorf("%s on=%v: On() = %v", def.Name, on, got)
			}
		}
	}
}

// Every entry of the registry, public or operator-only, is in the features
// view when it can be evaluated.
func TestEveryRegistryEntryAppearsInFeatures(t *testing.T) {
	srv := testServerWithSettings(t)
	lines := featureByName(srv.features())
	env := settingsEnv(t, srv)
	for _, def := range registeredServices() {
		line, ok := lines[def.Name]
		if def.Available != nil && !def.Available(env) {
			if ok {
				t.Errorf("%s is unavailable yet listed", def.Name)
			}
			continue
		}
		if !ok {
			t.Errorf("registry entry %q is missing from features", def.Name)
			continue
		}
		if line.Key != def.Key || line.Summary == "" {
			t.Errorf("%s line = %+v, want key %q and a summary", def.Name, line, def.Key)
		}
	}
	if len(lines) < 10 {
		t.Fatalf("only %d features: %v", len(lines), lines)
	}
}

func settingsEnv(t *testing.T, srv *Server) *FeatureEnv {
	t.Helper()
	entries, err := srv.admin.cfg.Settings.Show()
	if err != nil {
		t.Fatal(err)
	}
	env := &FeatureEnv{Srv: srv, Settings: map[string]settings.Entry{}}
	for _, entry := range entries {
		env.Settings[entry.Key] = entry
	}
	return env
}

func testServerWithSettings(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	base := filepath.Join(dir, "node.toml")
	text := "[node]\ndata_dir = \"" + dir + "\"\n[mesh]\nunlisted = true\n"
	if err := os.WriteFile(base, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(base, config.Config{}, func(data []byte) (any, error) { return config.Parse(data) })
	if _, err := store.Set("content.serve", `"off"`, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	srv := testServerWithConfig(t, func(c *ServerConfig) { c.Admin.Settings = store })
	srv.contentServer.SetServePolicy(content.ServeOff, nil) // as a restart would apply the override
	return srv
}

// The features view says where each key's value was set.
func TestFeaturesReportWhereEachValueWasSet(t *testing.T) {
	lines := featureByName(testServerWithSettings(t).features())
	cases := map[string]struct {
		on     bool
		source string
	}{
		"unlisted":    {true, FeatureSourceConfig},
		"content":     {false, FeatureSourceOverride},
		"closed_mesh": {false, FeatureSourceDefault},
	}
	for name, want := range cases {
		line := lines[name]
		if line.On != want.on || line.Source != want.source {
			t.Errorf("%s = %+v, want on=%v source=%s", name, line, want.on, want.source)
		}
	}
}

// Operator-only switches never appear in the public manifest, and nothing in
// the manifest services block carries an operator key or token.
func TestOperatorOnlyEntriesAreNotInTheManifest(t *testing.T) {
	srv := testServerWithSettings(t)
	services := manifestServices(t, srv)
	for _, def := range registeredServices() {
		if _, listed := services[def.Name]; listed != def.Public {
			t.Errorf("%s: listed in manifest = %v, public = %v", def.Name, listed, def.Public)
		}
	}
	raw, _ := json.Marshal(services)
	for _, leak := range []string{"test-token", "mesh.allowed_peers", "api.trust_proxy", "/admin"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("manifest services leak %q: %s", leak, raw)
		}
	}
}

// Every controlling key an entry names is a real setting key.
func TestRegistryKeysAreRealSettings(t *testing.T) {
	known := map[string]bool{}
	for _, key := range settings.KnownKeys(config.Config{}) {
		known[key.Name] = true
	}
	for _, def := range registeredServices() {
		if def.Key != "" && !known[def.Key] {
			t.Errorf("%s names unknown key %q", def.Name, def.Key)
		}
	}
}

func TestRegisterServiceRejectsDuplicatesAndPublicDetailMisuse(t *testing.T) {
	expectPanic := func(name string, def ServiceDef) {
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		RegisterService(def)
	}
	on := func(*FeatureEnv) bool { return true }
	expectPanic("duplicate", ServiceDef{Name: "broadcast", On: on})
	expectPanic("no name", ServiceDef{On: on})
	expectPanic("detail on private", ServiceDef{Name: "zz_private", On: on, Detail: func(*FeatureEnv) map[string]any { return nil }})
	expectPanic("public with Available", ServiceDef{Name: "zz_public", Public: true, On: on, Available: func(*FeatureEnv) bool { return true }})
}
