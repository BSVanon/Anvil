package v3engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// buildBRC26TaggedBEEF is a signed BRC-26 PushDrop UHRP advert in a tagged BEEF.
func buildBRC26TaggedBEEF(t *testing.T, hash []byte, url string) overlay.TaggedBEEF {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	w, err := wallet.NewCompletedProtoWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	fields := [][]byte{priv.PubKey().Compressed(), hash, []byte(url), util.VarInt(2000000000).Bytes(), util.VarInt(10).Bytes()}
	proto := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "uhrp advertisement"}
	locking, err := (&pushdrop.PushDrop{Wallet: w}).Lock(context.Background(), fields, proto, "1",
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		t.Fatalf("PushDrop Lock: %v", err)
	}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: locking, Satoshis: 1000})
	return overlay.TaggedBEEF{Beef: encodeFixtureBEEF(t, tx, true), Topics: []string{topics.UHRPTopicName}}
}

// postTagged posts tagged to /submit and returns the answer and its decoded STEAK.
func postTagged(t *testing.T, srvURL string, tagged overlay.TaggedBEEF) (*http.Response, map[string]topicAdmittance) {
	t.Helper()
	topicsJSON, _ := json.Marshal(tagged.Topics)
	req, _ := http.NewRequest(http.MethodPost, srvURL+"/submit", bytes.NewReader(tagged.Beef))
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

func submitServer(t *testing.T, mutate func(*Config)) (*engine.Engine, string) {
	t.Helper()
	eng, _ := newTestEngineWith(t, mutate)
	mux := http.NewServeMux()
	NewHandlers(eng).Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return eng, srv.URL
}

// A canonical BRC-26 PushDrop advert is admitted under either key value with
// no notice and no count: the notice is for the legacy form only.
func TestSubmitHandler_BRC26AdvertGetsNoNoticeUnderEitherKey(t *testing.T) {
	for name, mutate := range map[string]func(*Config){"key true": nil, "key false": refuseLegacyUHRP} {
		t.Run(name, func(t *testing.T) {
			_, url := submitServer(t, mutate)
			before := topics.UHRPLegacySubmits()
			resp, steak := postTagged(t, url, buildBRC26TaggedBEEF(t, bytes.Repeat([]byte{0x42}, 32), "https://canonical.example.test/a"))
			if got := steak[topics.UHRPTopicName].OutputsToAdmit; len(got) != 1 {
				t.Fatalf("the BRC-26 advert must be admitted, got %v", got)
			}
			if got := resp.Header.Get(uhrpNoticeHeaderName); got != "" {
				t.Fatalf("%s = %q, want none on a canonical advert", uhrpNoticeHeaderName, got)
			}
			if got := topics.UHRPLegacySubmits() - before; got != 0 {
				t.Fatalf("a canonical advert moved the legacy count by %d", got)
			}
		})
	}
}

// With the key off, a refused transaction sent again answers 200 with the same
// empty admission and no notice, and the same transaction delivered as a
// historical submit (GASP) admits nothing.
func TestSubmitHandler_RefusedLegacyResubmitAndHistoricalDeliveryAdmitNothing(t *testing.T) {
	eng, url := submitServer(t, refuseLegacyUHRP)
	tagged := buildUHRPTaggedBEEF(t, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://example.test/x", "image/png", true)

	resp, steak := postTagged(t, url, tagged)
	if got := resp.Header.Get(uhrpNoticeHeaderName); got != "uhrp_legacy_refused" || len(steak[topics.UHRPTopicName].OutputsToAdmit) != 0 {
		t.Fatalf("first submit: notice %q, steak %v; want the refusal", got, steak)
	}
	resp, steak = postTagged(t, url, tagged)
	if got := resp.Header.Get(uhrpNoticeHeaderName); got != "" {
		t.Fatalf("resubmit: %s = %q, want no notice", uhrpNoticeHeaderName, got)
	}
	if got := steak[topics.UHRPTopicName].OutputsToAdmit; len(got) != 0 {
		t.Fatalf("resubmit admitted %v, want the same empty admission", got)
	}
	historical, err := eng.Submit(context.Background(), tagged, engine.SubmitModeHistorical, nil)
	if err != nil {
		t.Fatalf("historical Submit: %v", err)
	}
	if inst := historical[topics.UHRPTopicName]; inst != nil && len(inst.OutputsToAdmit) != 0 {
		t.Fatalf("the refused transaction delivered as history admitted %v, want 0", inst.OutputsToAdmit)
	}
}
