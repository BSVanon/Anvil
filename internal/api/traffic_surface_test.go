package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/gossip"
)

func trafficServer(t *testing.T, public bool, manager *gossip.Manager) (*Server, *counters.Registry) {
	return trafficServerAt(t, public, manager, time.Now)
}

func trafficServerAt(t *testing.T, public bool, manager *gossip.Manager, now func() time.Time) (*Server, *counters.Registry) {
	t.Helper()
	reg := counters.NewRegistryWithClock(now)
	reg.Counter(counters.BroadcastsAccepted).Add(9)
	reg.Earn("direct", 777)
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Admin.Mode = "node"
		cfg.GossipMgr = manager
		cfg.Traffic = TrafficConfig{Registry: reg, Public: public}
	})
	return srv, reg
}

func getBody(t *testing.T, srv *Server, path string, operator bool) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if operator {
		req.Header.Set("X-Anvil-Auth", "test-token")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestPublicStatsTrafficBlockGating(t *testing.T) {
	_, member := topologyKey(t)
	cases := []struct {
		name    string
		public  bool
		manager *gossip.Manager
		want    bool
	}{
		{"open, listed, public_traffic on", true, gossip.NewManager(gossip.ManagerConfig{}), true},
		{"public_traffic off", false, gossip.NewManager(gossip.ManagerConfig{}), false},
		{"closed node", true, gossip.NewManager(gossip.ManagerConfig{AllowedPeers: []string{member}}), false},
		{"unlisted node", true, gossip.NewManager(gossip.ManagerConfig{Unlisted: true}), false},
		{"no mesh manager", true, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := trafficServer(t, tc.public, tc.manager)
			code, body := getBody(t, srv, "/stats", false)
			if code != http.StatusOK {
				t.Fatalf("/stats = %d %s", code, body)
			}
			if has := strings.Contains(body, `"traffic"`); has != tc.want {
				t.Fatalf("traffic block present = %v, want %v: %s", has, tc.want, body)
			}
		})
	}
}

func TestPublicTrafficShowsCompletedHoursOnly(t *testing.T) {
	clock := time.Date(2026, 12, 3, 10, 20, 0, 0, time.UTC)
	srv, reg := trafficServerAt(t, true, gossip.NewManager(gossip.ManagerConfig{}), func() time.Time { return clock })
	read := func() counters.PublicView {
		_, body := getBody(t, srv, "/stats", false)
		var stats struct {
			Traffic counters.PublicView `json:"traffic"`
		}
		if err := json.Unmarshal([]byte(body), &stats); err != nil {
			t.Fatal(err)
		}
		return stats.Traffic
	}
	// The 9 counted at setup are in the current hour: not public yet.
	view := read()
	if got := view.Totals[counters.BroadcastsAccepted]; got != 0 {
		t.Fatalf("current hour appeared publicly: totals=%v", view.Totals)
	}
	if got := view.Last24h[counters.BroadcastsAccepted]; got != 0 {
		t.Fatalf("current hour appeared in last_24h: %v", view.Last24h)
	}
	if reg.Operator().Families[counters.BroadcastsAccepted].CurrentHour != 9 {
		t.Fatal("the operator view lost the current hour")
	}
	// Once the hour completes, the same 9 are public.
	clock = clock.Add(time.Hour)
	view = read()
	if view.Totals[counters.BroadcastsAccepted] != 9 || view.Last24h[counters.BroadcastsAccepted] != 9 {
		t.Fatalf("a completed hour is not public: totals=%v last_24h=%v", view.Totals, view.Last24h)
	}
}

func TestEarningsAreOperatorOnly(t *testing.T) {
	srv, _ := trafficServer(t, true, gossip.NewManager(gossip.ManagerConfig{}))
	code, body := getBody(t, srv, "/admin/node", true)
	if code != http.StatusOK {
		t.Fatalf("/admin/node = %d %s", code, body)
	}
	var node struct {
		Traffic counters.OperatorView `json:"traffic"`
	}
	if err := json.Unmarshal([]byte(body), &node); err != nil {
		t.Fatal(err)
	}
	if node.Traffic.Earnings["direct"].Total != 777 || node.Traffic.Families[counters.BroadcastsAccepted].Total != 9 {
		t.Fatalf("operator traffic view = %+v", node.Traffic)
	}
	if code, body := getBody(t, srv, "/admin/node", false); code != http.StatusUnauthorized || strings.Contains(body, "earnings") {
		t.Fatalf("unauthenticated /admin/node = %d %s", code, body)
	} else {
		assertNoEarningsField(t, "/admin/node (unauthenticated)", body)
	}
	for _, path := range []string{"/status", "/mesh/status", "/stats", "/.well-known/x402", "/.well-known/anvil", "/.well-known/x402-info"} {
		for _, operator := range []bool{false, true} {
			code, body := getBody(t, srv, path, operator)
			if code != http.StatusOK {
				t.Fatalf("route %s (operator=%v) = %d %s", path, operator, code, body)
			}
			if strings.Contains(body, "earnings") || earnedTotalToken.MatchString(body) {
				t.Fatalf("route %s (operator=%v) exposed earnings: %s", path, operator, body)
			}
			assertNoEarningsField(t, fmt.Sprintf("%s (operator=%v)", path, operator), body)
		}
	}
}

// earnedTotalToken finds the fixture's 777 sats as a whole number anywhere in a
// body, string values included, but not as digits inside a longer number
// such as a clock-derived sync lag (567678777).
var earnedTotalToken = regexp.MustCompile(`(^|[^0-9])777([^0-9]|$)`)

// assertNoEarningsField parses body as JSON and walks every object and array
// in it: no key names earnings at any depth, and no number is the 777 sats
// the fixture earned. A field is judged by its parsed name and value, not by
// the bytes of the document.
func assertNoEarningsField(t *testing.T, where, body string) {
	t.Helper()
	var doc any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%s is not a JSON document: %v: %s", where, err, body)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch node := v.(type) {
		case map[string]any:
			for key, child := range node {
				if strings.EqualFold(key, "earnings") {
					t.Fatalf("%s has an earnings field at %s.%s", where, path, key)
				}
				walk(path+"."+key, child)
			}
		case []any:
			for i, child := range node {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		case float64:
			if node == 777 {
				t.Fatalf("%s carries the earned total at %s", where, path)
			}
		}
	}
	walk("$", doc)
}

func TestNoOtherAPISourceCanExposeEarnings(t *testing.T) {
	// By type: the public view has no earnings field, and a registry holding
	// earnings renders none of them through Public().
	for i := 0; i < reflect.TypeOf(counters.PublicView{}).NumField(); i++ {
		if f := reflect.TypeOf(counters.PublicView{}).Field(i); strings.Contains(strings.ToLower(f.Name+f.Tag.Get("json")), "earn") {
			t.Fatalf("counters.PublicView has an earnings field: %s", f.Name)
		}
	}
	reg := counters.NewRegistry()
	reg.Earn("direct", 4242)
	raw, _ := json.Marshal(reg.Public())
	if strings.Contains(string(raw), "earn") || strings.Contains(string(raw), "4242") {
		t.Fatalf("Public() exposes earnings: %s", raw)
	}
	// By source: only the two files that build the operator view may reach it.
	_, current, _, _ := runtime.Caller(0)
	dir := filepath.Dir(current)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			name == "admin_node.go" || name == "traffic.go" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "operatorTrafficView") || strings.Contains(string(body), ".Operator()") {
			t.Fatalf("%s can expose the operator traffic view", name)
		}
	}
}
