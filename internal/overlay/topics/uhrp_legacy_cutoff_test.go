package topics_test

// Row 339 (fix 1): tm_uhrp admits a NEW legacy OP_FALSE OP_RETURN "UHRP" advert
// by default, as v3.10.1 did (BRC-26 defines only the signed PushDrop advert).
// With overlay.uhrp_legacy_admit = false a node refuses it from a current
// submission; a historical submission (GASP sync) and everything stored are
// untouched.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func legacyAdvertTx(t *testing.T, seed []byte) (*transaction.Transaction, string) {
	t.Helper()
	hashHex := topics.HashContent(seed)
	legacyScript, err := topics.BuildUHRPScript(hashHex, "https://legacy.example.test/a", "text/plain")
	if err != nil {
		t.Fatalf("BuildUHRPScript: %v", err)
	}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: script.NewFromBytes(legacyScript), Satoshis: 0})
	return tx, hashHex
}

func submitMode(t *testing.T, eng *engine.Engine, tx *transaction.Transaction, mode engine.SumbitMode) overlay.Steak {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatalf("NewBeefFromTransaction: %v", err)
	}
	raw, err := beef.Bytes()
	if err != nil {
		t.Fatalf("beef.Bytes: %v", err)
	}
	steak, err := v3engine.Submit(context.Background(), eng, overlay.TaggedBEEF{Beef: raw, Topics: []string{topics.UHRPTopicName}}, mode, nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return steak
}

func uhrpLookupCount(t *testing.T, eng *engine.Engine, hashHex string) int {
	t.Helper()
	q, err := json.Marshal(topics.UHRPLookupQuery{ContentHash: hashHex})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	answer, err := eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: q})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	return len(answer.Outputs)
}

func admitted(steak overlay.Steak) int {
	inst := steak[topics.UHRPTopicName]
	if inst == nil {
		return 0
	}
	return len(inst.OutputsToAdmit)
}

func refuseLegacy(cfg *v3engine.Config) { cfg.UHRPLegacyRefuse = true }

// TestUHRPLegacyDefault_NewLegacyAdvertAdmitted: with the key unset (the
// zero Config) a current submission of a legacy advert is admitted and
// resolvable, as in v3.10.1. Fails on the release that refused by default.
func TestUHRPLegacyDefault_NewLegacyAdvertAdmitted(t *testing.T) {
	eng := newTestEngine(t)
	tx, hashHex := legacyAdvertTx(t, []byte("row 339 current legacy default"))
	steak := submitMode(t, eng, tx, engine.SubmitModeCurrent)
	if n := admitted(steak); n != 1 {
		t.Fatalf("a new legacy advert must be admitted by default, got %d admitted", n)
	}
	if n := uhrpLookupCount(t, eng, hashHex); n != 1 {
		t.Fatalf("an admitted legacy advert must resolve, got %d outputs", n)
	}
}

// TestUHRPLegacyCutoff_NewLegacyAdvertRefusedWhenKeyOff: overlay.uhrp_legacy_admit
// = false refuses a current legacy advert (the row 339 behaviour, opt-in).
func TestUHRPLegacyCutoff_NewLegacyAdvertRefusedWhenKeyOff(t *testing.T) {
	eng := newTestEngineWith(t, refuseLegacy)
	tx, hashHex := legacyAdvertTx(t, []byte("row 339 current legacy"))
	steak := submitMode(t, eng, tx, engine.SubmitModeCurrent)
	if n := admitted(steak); n != 0 {
		t.Fatalf("a new legacy advert must not be admitted with the key off, got %d admitted", n)
	}
	if n := uhrpLookupCount(t, eng, hashHex); n != 0 {
		t.Fatalf("a refused legacy advert must not resolve, got %d outputs", n)
	}
}

// TestUHRPLegacyCutoff_HistoricalLegacyStillAdmitted pins the preserved
// side: history delivered as a historical submission is admitted and served
// even with the key off.
func TestUHRPLegacyCutoff_HistoricalLegacyStillAdmitted(t *testing.T) {
	eng := newTestEngineWith(t, refuseLegacy)
	tx, hashHex := legacyAdvertTx(t, []byte("row 339 historical legacy"))
	steak := submitMode(t, eng, tx, engine.SubmitModeHistorical)
	if n := admitted(steak); n != 1 {
		t.Fatalf("historical legacy advert must still be admitted, got %d", n)
	}
	if n := uhrpLookupCount(t, eng, hashHex); n != 1 {
		t.Fatalf("historical legacy advert must resolve, got %d outputs", n)
	}
}

// TestUHRPLegacyCutoff_BRC26StillAdmittedCurrent pins that the signed
// canonical advert is untouched by the key.
func TestUHRPLegacyCutoff_BRC26StillAdmittedCurrent(t *testing.T) {
	eng := newTestEngineWith(t, refuseLegacy)
	hash := freshHash32(0x39)
	advert := buildFreshBRC26Advert(t, hash, "https://canonical.example.test/a")
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: advert.script, Satoshis: 1000})
	steak := submitMode(t, eng, tx, engine.SubmitModeCurrent)
	if n := admitted(steak); n != 1 {
		t.Fatalf("a current BRC-26 advert must be admitted, got %d", n)
	}
	if n := uhrpLookupCount(t, eng, hex.EncodeToString(hash)); n != 1 {
		t.Fatalf("a current BRC-26 advert must resolve, got %d outputs", n)
	}
}

// TestUHRPLegacyLibraryDefaultsAdmit: every library constructor agrees with
// the shipped default (admit): a manager with no options and UHRPCanonical
// admit a current legacy advert.
func TestUHRPLegacyLibraryDefaultsAdmit(t *testing.T) {
	tx, _ := legacyAdvertTx(t, []byte("library default"))
	ctx := topics.WithCurrentSubmission(context.Background())
	inst, err := topics.NewUHRPTopicManager().AdmitContext(ctx, tx.Bytes(), nil)
	if err != nil || len(inst.OutputsToAdmit) != 1 {
		t.Fatalf("NewUHRPTopicManager default: admitted=%v err=%v", inst, err)
	}
	inst, err = topics.NewUHRPTopicManagerWith([]topics.UHRPOption{topics.WithUHRPLegacyAdmit(false)}).AdmitContext(ctx, tx.Bytes(), nil)
	if err != nil || (inst != nil && len(inst.OutputsToAdmit) != 0) {
		t.Fatalf("WithUHRPLegacyAdmit(false): admitted=%v err=%v", inst, err)
	}
}
