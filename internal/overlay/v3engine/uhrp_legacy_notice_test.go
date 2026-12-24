package v3engine

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

const uhrpNoticeHeaderName = "X-Overlay-Notice"

func refuseLegacyUHRP(cfg *Config) { cfg.UHRPLegacyRefuse = true }

func exposeStub(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Expose-Headers", "X-Overlay-Truncated") // stands in for the CORS wrapper
		next(w, r)
	}
}

// postLegacyUHRP posts a new legacy advert to /submit on an engine built with
// mutate, behind wrap (nil for none), and returns the answer and its STEAK.
func postLegacyUHRP(t *testing.T, mutate func(*Config), wrap Middleware, hashHex string) (*http.Response, map[string]topicAdmittance) {
	t.Helper()
	eng, _ := newTestEngineWith(t, mutate)
	mux := http.NewServeMux()
	NewHandlers(eng).Register(mux, wrap)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	tagged := buildUHRPTaggedBEEF(t, hashHex, "https://example.test/x", "image/png", true)
	topicsJSON, _ := json.Marshal(tagged.Topics)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/submit", bytes.NewReader(tagged.Beef))
	req.Header.Set("x-topics", string(topicsJSON))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /submit: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, raw)
	}
	var steak map[string]topicAdmittance
	if err := json.Unmarshal(raw, &steak); err != nil {
		t.Fatalf("decode steak: %v (%s)", err, raw)
	}
	return resp, steak
}

// With overlay.uhrp_legacy_admit unset (the engine Config zero value) a new
// legacy advert is admitted as v3.10.1 admitted it, and the 200 answer carries
// the deprecation notice and counts for the overlay.uhrp_legacy doctor row.
func TestSubmitHandler_LegacyUHRPAdmittedByDefaultWithDeprecationNotice(t *testing.T) {
	before := topics.UHRPLegacySubmits()
	resp, steak := postLegacyUHRP(t, nil, exposeStub, "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
	if got := steak[topics.UHRPTopicName].OutputsToAdmit; len(got) != 1 {
		t.Fatalf("a new legacy advert must be admitted by default, got %v", got)
	}
	if got := resp.Header.Get(uhrpNoticeHeaderName); got != "uhrp_legacy_deprecated" {
		t.Fatalf("%s = %q, want uhrp_legacy_deprecated", uhrpNoticeHeaderName, got)
	}
	if got := resp.Header.Get("Access-Control-Expose-Headers"); got != "X-Overlay-Truncated, X-Overlay-Notice" {
		t.Fatalf("expose list = %q, want the notice appended", got)
	}
	if got := topics.UHRPLegacySubmits() - before; got != 1 {
		t.Fatalf("legacy submit count rose by %d, want 1", got)
	}
}

// With the key off a new legacy advert admits nothing and the answer says so;
// it is not counted as an admitted legacy submit.
func TestSubmitHandler_LegacyUHRPRefusedWhenKeyOff(t *testing.T) {
	before := topics.UHRPLegacySubmits()
	resp, steak := postLegacyUHRP(t, refuseLegacyUHRP, exposeStub, "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd")
	if got := steak[topics.UHRPTopicName].OutputsToAdmit; len(got) != 0 {
		t.Fatalf("uhrp_legacy_admit=false must refuse the legacy advert, got %v", got)
	}
	if got := resp.Header.Get(uhrpNoticeHeaderName); got != "uhrp_legacy_refused" {
		t.Fatalf("%s = %q, want uhrp_legacy_refused", uhrpNoticeHeaderName, got)
	}
	if got := topics.UHRPLegacySubmits() - before; got != 0 {
		t.Fatalf("a refused submit was counted as admitted (%d)", got)
	}
}

// Through the real api.CorsWrap, both notices reach a browser: each answer's
// Access-Control-Expose-Headers names X-Overlay-Notice.
func TestSubmitHandler_UHRPNoticesExposedThroughCorsWrap(t *testing.T) {
	wrap := api.NewServer(api.ServerConfig{}).CorsWrap
	for name, tc := range map[string]struct {
		mutate func(*Config)
		hash   string
		want   string
	}{
		"deprecated": {nil, strings.Repeat("ab", 32), "uhrp_legacy_deprecated"},
		"refused":    {refuseLegacyUHRP, strings.Repeat("cd", 32), "uhrp_legacy_refused"},
	} {
		resp, _ := postLegacyUHRP(t, tc.mutate, wrap, tc.hash)
		if got := resp.Header.Get(uhrpNoticeHeaderName); got != tc.want {
			t.Fatalf("%s: %s = %q, want %s", name, uhrpNoticeHeaderName, got, tc.want)
		}
		if exposed := resp.Header.Get("Access-Control-Expose-Headers"); !strings.Contains(exposed, uhrpNoticeHeaderName) || !strings.Contains(exposed, "X-Overlay-Gasp-Enabled") {
			t.Fatalf("%s: CorsWrap expose list = %q, want the wrapper's list plus %s", name, exposed, uhrpNoticeHeaderName)
		}
	}
}
