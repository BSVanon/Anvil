package wallet

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	anvilstorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

func actionIsUnsigned(t *testing.T, nw *NodeWallet, reference []byte) bool {
	t.Helper()
	rows, err := nw.provider.TransactionEntity().Read().Reference().Equals(string(reference)).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("action row = %+v error=%v", rows, err)
	}
	return rows[0].Status == "unsigned"
}

// The runtime abort leaves a node-labelled unsigned action younger than the
// minimum age and aborts it once it is older.
func TestRuntimeAbortLeavesYoungNodeActionAndAbortsOldOne(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	insertedEarning(t, nw, "age-action")
	created, _, _ := unsignedWithdrawalWith(t, nw, []string{withdrawOriginator, nodeaction.Label}, withdrawOriginator)
	reference := created.SignableTransaction.Reference

	if aborted, err := nw.AbortNodeUnsignedActions(ctx, time.Hour); err != nil || aborted != 0 {
		t.Fatalf("abort with a one-hour age = %d, error=%v, want the young action left", aborted, err)
	}
	if !actionIsUnsigned(t, nw, reference) {
		t.Fatal("the young node action was aborted")
	}
	time.Sleep(20 * time.Millisecond)
	if aborted, err := nw.AbortNodeUnsignedActions(ctx, 10*time.Millisecond); err != nil || aborted != 1 {
		t.Fatalf("abort once older than the age = %d, error=%v, want 1", aborted, err)
	}
	if actionIsUnsigned(t, nw, reference) {
		t.Fatal("the old node action is still unsigned")
	}
}

// The runtime abort aborts only an action that carries every extra label
// given: one without it is left, with its input still reserved.
func TestRuntimeAbortRequiresEveryExtraLabel(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	insertedEarning(t, nw, "extra-with")
	with, _, _ := unsignedWithdrawalWith(t, nw, []string{withdrawOriginator, nodeaction.Label, "recovery-label"}, withdrawOriginator)
	insertedEarning(t, nw, "extra-without")
	without, _, _ := unsignedWithdrawalWith(t, nw, []string{withdrawOriginator, nodeaction.Label}, withdrawOriginator)

	aborted, err := nw.AbortNodeUnsignedActions(ctx, 0, "recovery-label")
	if err != nil || aborted != 1 {
		t.Fatalf("abort with an extra label = %d, error=%v, want 1", aborted, err)
	}
	if actionIsUnsigned(t, nw, with.SignableTransaction.Reference) {
		t.Fatal("the action with the extra label is still unsigned")
	}
	if !actionIsUnsigned(t, nw, without.SignableTransaction.Reference) {
		t.Fatal("the action without the extra label was aborted")
	}
}

// A failed prune inside ScanCandidates is logged as a warning with the error
// class and a count only, and the scan still returns.
func TestScanCandidatesLogsAFailedPruneWithoutContent(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := newPaymentScriptStore(db)
	var out bytes.Buffer
	store.SetLogger(slog.New(slog.NewTextHandler(&out, nil)))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, _ = store.ScanCandidates(time.Now())
	logged := out.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "error_class=") || !strings.Contains(logged, "failures=1") {
		t.Fatalf("prune failure log = %q, want a warning with the error class and count", logged)
	}
	if strings.Contains(logged, "script_hex") || strings.Contains(logged, "key_id") {
		t.Fatalf("prune failure log carries script content: %q", logged)
	}
}

// The node's storage advert, renewal and revocation carry the node label, so the
// node's own abort of an unsigned action finds them.
func TestStorageAdvertRenewalAndRevocationCarryTheNodeLabel(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	fundStorageWallet(t, nw)
	advertiser := anvilstorage.NewAdvertiser(nw.Wallet(), "https://storage.invalid", nil)
	obj := anvilstorage.Object{ID: "labelled", Hash: strings.Repeat("0", 64), Size: 1, Expiry: 2_000_000_000}
	advert, _, err := advertiser.Mint(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	obj.AdvertOutpoint, obj.AdvertBEEF = advert.Outpoint, advert.BEEF
	// The background broadcaster of the advert may hold the SQLite file for a
	// moment; a locked database is retried, any other error fails the test.
	var renewed anvilstorage.Advertisement
	for attempt := 0; ; attempt++ {
		renewed, _, err = advertiser.MintRenewal(ctx, obj, 2_100_000_000)
		if err == nil {
			break
		}
		if attempt >= 20 || !strings.Contains(err.Error(), "database is locked") {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	obj.AdvertOutpoint, obj.AdvertBEEF = renewed.Outpoint, renewed.BEEF
	for attempt := 0; ; attempt++ {
		_, err = advertiser.BuildRevocation(ctx, obj, renewed, nil, nil)
		if err == nil {
			break
		}
		if attempt >= 20 || !strings.Contains(err.Error(), "database is locked") {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, description := range []string{"UHRP content availability advertisement", "Renew UHRP content availability advertisement", "Revoke UHRP content availability advertisement"} {
		rows, err := nw.provider.TransactionEntity().Read().DescriptionContains().Equals(description).Find(ctx)
		if err != nil {
			t.Fatal(err)
		}
		exact := 0
		for _, row := range rows {
			// Only a row whose description is exactly the one named counts: a
			// longer description that merely contains it proves nothing.
			if row.Description != description {
				continue
			}
			exact++
			carries := false
			for _, label := range row.Labels {
				carries = carries || label == nodeaction.Label
			}
			if !carries {
				t.Fatalf("%q action labels = %v, want the node label", description, row.Labels)
			}
		}
		if exact == 0 {
			t.Fatalf("%q: no action row has exactly this description (%d rows)", description, len(rows))
		}
	}
}
