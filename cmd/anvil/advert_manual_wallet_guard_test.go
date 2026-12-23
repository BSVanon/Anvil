package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestWalletCreateActionRefusesSignedManualAdvertBeforeSubmit(t *testing.T) {
	arc := &advertARC{}
	funding := openFundedAdvertWallet(t, 50_000, arc.client(t), true)
	dir := t.TempDir()
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	funding.wallet.SetNodePoster(p.Poster)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	tagged, err := adv.CreateAdvertisements(oneAdvert)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	funding.mine(t, parent)
	beef, err := parent.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := funding.proofs.StoreBEEF(beef); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	name := oneAdvert[0].TopicOrServiceName
	outpoint := (transaction.Outpoint{Txid: *parent.TxID()}).String()
	ads := []*advertiser.Advertisement{{Protocol: overlay.ProtocolSHIP, TopicOrService: name, Beef: beef}}
	tagged, txid, err := adv.BuildReservedRevocation(t.Context(), ads, nil, func(ref []byte, inputs []string) error {
		intent := nodepost.Intent{Reference: string(ref), Names: []string{name}, Topics: []string{"tm_ship"},
			Outpoints: []string{outpoint}, Reserved: inputs, Selection: "manual-guard-selection"}
		return p.Reserve("manual-guard", nodepost.ManualWithdrawal, intent, nil, time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 2 || entries[1].Stage != nodepost.StageIntent {
		t.Fatalf("manual withdrawal must still be an intent: %+v, %v", entries, err)
	}
	mux := http.NewServeMux()
	funding.wallet.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	initial, initialWalk := len(arc.posted()), len(walk.ids)
	candidate := nodepost.Candidate{TxID: txid.String(), Reference: entries[1].Intent.Reference, Signed: tagged.Beef}
	change, err := funding.wallet.SnapshotChange(t.Context(), candidate)
	if err != nil || len(change) == 0 {
		t.Fatalf("manual change: %v, %v", change, err)
	}
	raw, err := json.Marshal(append([]byte(nil), tagged.Beef...))
	if err != nil {
		t.Fatal(err)
	}
	point := fmt.Sprintf("%s.%d", txid.String(), change[0].Index)
	for _, body := range []string{
		fmt.Sprintf(`{"description":"Post held action","options":{"sendWith":[%q],"acceptDelayedBroadcast":false}}`, txid.String()),
		fmt.Sprintf(`{"description":"Spend held change","inputBEEF":%s,"inputs":[{"outpoint":%q,"unlockingScriptLength":108,"inputDescription":"Held change"}],"options":{"noSend":true}}`, raw, point),
		fmt.Sprintf(`{"description":"Use held change","outputs":[{"lockingScript":"51","satoshis":1,"outputDescription":"Test output"}],"options":{"noSend":true,"noSendChange":[%q]}}`, point),
	} {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/wallet/create-action", strings.NewReader(body)))
		if res.Code != http.StatusConflict || res.Body.String() != "{\"error\":\"wallet_advert_output_held\"}\n" {
			t.Errorf("create-action returned %d %s", res.Code, res.Body.String())
		}
	}
	if len(arc.posted()) != initial || len(walk.ids) != initialWalk {
		t.Fatalf("manual action posted. wallet %v, module %v", arc.posted()[initial:], walk.ids[initialWalk:])
	}
}
