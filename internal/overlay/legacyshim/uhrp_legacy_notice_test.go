package legacyshim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func refuseLegacyUHRP(cfg *v3engine.Config) { cfg.UHRPLegacyRefuse = true }

// postLegacyUHRPTo posts a new legacy advert to /overlay/submit on shim and
// returns the answer and its body.
func postLegacyUHRPTo(t *testing.T, shim *legacyshim.Shim, wrap legacyshim.Middleware, hashHex string) (*http.Response, []byte) {
	t.Helper()
	mux := http.NewServeMux()
	shim.Register(mux, wrap)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	body, _ := json.Marshal(map[string]any{
		"beef":   buildUHRPAtomicBEEF(t, hashHex),
		"topics": []string{topics.UHRPTopicName},
	})
	resp, err := http.Post(srv.URL+"/overlay/submit", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /overlay/submit: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, raw)
	}
	return resp, raw
}

func postLegacyUHRPViaShim(t *testing.T, mutate func(*v3engine.Config), wrap legacyshim.Middleware, hashHex string) (*http.Response, []byte) {
	t.Helper()
	return postLegacyUHRPTo(t, newWiredShimWith(t, mutate), wrap, hashHex)
}

func admittedByUHRP(t *testing.T, raw []byte) int {
	t.Helper()
	var steak map[string]map[string][]int
	if err := json.Unmarshal(raw, &steak); err != nil {
		t.Fatalf("decode steak: %v (body %s)", err, raw)
	}
	return len(steak[topics.UHRPTopicName]["outputsToAdmit"])
}

// /overlay/submit admits a new legacy advert with the key unset (v3.10.1
// behaviour) and answers with the deprecation notice.
func TestLegacySubmit_LegacyUHRPAdmittedByDefaultWithDeprecationNotice(t *testing.T) {
	before := topics.UHRPLegacySubmits()
	resp, raw := postLegacyUHRPViaShim(t, nil, nil, "3333333333333333333333333333333333333333333333333333333333333333")
	if got := resp.Header.Get("X-Overlay-Notice"); got != "uhrp_legacy_deprecated" {
		t.Fatalf("X-Overlay-Notice = %q, want uhrp_legacy_deprecated (body %s)", got, raw)
	}
	if n := admittedByUHRP(t, raw); n != 1 {
		t.Fatalf("a new legacy advert must be admitted by default, got %d (body %s)", n, raw)
	}
	if got := topics.UHRPLegacySubmits() - before; got != 1 {
		t.Fatalf("legacy submit count rose by %d, want 1", got)
	}
}

// With the key off, /overlay/submit refuses a new legacy advert and says so.
func TestLegacySubmit_LegacyUHRPRefusedWhenKeyOff(t *testing.T) {
	resp, raw := postLegacyUHRPViaShim(t, refuseLegacyUHRP, nil, "2222222222222222222222222222222222222222222222222222222222222222")
	if got := resp.Header.Get("X-Overlay-Notice"); got != "uhrp_legacy_refused" {
		t.Fatalf("X-Overlay-Notice = %q, want uhrp_legacy_refused (body %s)", got, raw)
	}
	if n := admittedByUHRP(t, raw); n != 0 {
		t.Fatalf("legacy advert must not be admitted, got %d (body %s)", n, raw)
	}
}

// Through the real api.CorsWrap, /overlay/submit exposes X-Overlay-Notice for
// both notices (the shim appends it to the wrapper's expose list).
func TestLegacySubmit_UHRPNoticesExposedThroughCorsWrap(t *testing.T) {
	wrap := legacyshim.Middleware(api.NewServer(api.ServerConfig{}).CorsWrap)
	for name, tc := range map[string]struct {
		mutate func(*v3engine.Config)
		hash   string
		want   string
	}{
		"deprecated": {nil, strings.Repeat("ab", 32), "uhrp_legacy_deprecated"},
		"refused":    {refuseLegacyUHRP, strings.Repeat("cd", 32), "uhrp_legacy_refused"},
	} {
		resp, raw := postLegacyUHRPViaShim(t, tc.mutate, wrap, tc.hash)
		if got := resp.Header.Get("X-Overlay-Notice"); got != tc.want {
			t.Fatalf("%s: X-Overlay-Notice = %q, want %s (body %s)", name, got, tc.want, raw)
		}
		if exposed := resp.Header.Get("Access-Control-Expose-Headers"); !strings.Contains(exposed, "X-Overlay-Notice") || !strings.Contains(exposed, "X-Overlay-Gasp-Enabled") {
			t.Fatalf("%s: expose list = %q, want the wrapper's list plus X-Overlay-Notice", name, exposed)
		}
	}
}

// refusingEngine is a non-*engine.Engine fake (the shim's raw-engine
// fallback). Its Submit runs a UHRP manager set to refuse legacy adverts with
// the context the shim gave it, so the advert is refused only if the shim
// marked the submit current.
type refusingEngine struct{}

func (refusingEngine) Submit(ctx context.Context, tagged overlay.TaggedBEEF, _ engine.SumbitMode, _ engine.OnSteakReady) (overlay.Steak, error) {
	_, tx, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		return nil, err
	}
	manager := topics.NewUHRPTopicManagerWith([]topics.UHRPOption{topics.WithUHRPLegacyAdmit(false)})
	inst, err := manager.AdmitContext(ctx, tx.Bytes(), nil)
	if err != nil {
		return nil, err
	}
	admit := &overlay.AdmittanceInstructions{}
	if inst != nil {
		for _, i := range inst.OutputsToAdmit {
			admit.OutputsToAdmit = append(admit.OutputsToAdmit, uint32(i))
		}
	}
	return overlay.Steak{topics.UHRPTopicName: admit}, nil
}
func (refusingEngine) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return nil, nil
}
func (refusingEngine) ListTopicManagers() map[string]*overlay.MetaData          { return nil }
func (refusingEngine) ListLookupServiceProviders() map[string]*overlay.MetaData { return nil }

// The raw-engine fallback marks its submit current, so a refusing UHRP manager
// refuses the legacy advert there too, and the notice is set.
func TestLegacySubmit_RawEngineFallbackMarksSubmitCurrent(t *testing.T) {
	resp, raw := postLegacyUHRPTo(t, &legacyshim.Shim{Engine: refusingEngine{}}, nil, "4444444444444444444444444444444444444444444444444444444444444444")
	if n := admittedByUHRP(t, raw); n != 0 {
		t.Fatalf("the fallback must refuse a legacy advert under a refusing manager, admitted %d (body %s)", n, raw)
	}
	if got := resp.Header.Get("X-Overlay-Notice"); got != "uhrp_legacy_refused" {
		t.Fatalf("X-Overlay-Notice = %q, want uhrp_legacy_refused (body %s)", got, raw)
	}
}
