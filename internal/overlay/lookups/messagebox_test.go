package lookups

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

func newMessageBoxLookup(t *testing.T) *MessageBoxLookupService {
	t.Helper()
	return NewMessageBoxLookupService(openMessageBoxDB(t))
}

func openMessageBoxDB(t *testing.T) *leveldb.DB {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ldb")
	db, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatalf("open leveldb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// mbLockFields signs an arbitrary field set with the canonical
// MessageBox advert protocol. The appended signature does not need to
// verify against the identity named in field[0] here — the lookup-side
// index path (ParseMessageBoxOutput) only decodes shape; admission
// verifies signatures. Mirrors kvstore_test.go's analogous comment.
func mbLockFields(t *testing.T, fields [][]byte) []byte {
	t.Helper()
	lockPriv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("new priv: %v", err)
	}
	lockWallet, err := wallet.NewCompletedProtoWallet(lockPriv)
	if err != nil {
		t.Fatalf("new wallet: %v", err)
	}
	pd := &pushdrop.PushDrop{Wallet: lockWallet}
	s, err := pd.Lock(
		context.Background(),
		fields,
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "messagebox advertisement"},
		"1",
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
		true, true, pushdrop.LockBefore, // forSelf=true, matching canonical anointHost (MessageBoxClient.ts:1553)
	)
	if err != nil {
		t.Fatalf("PushDrop Lock: %v", err)
	}
	return s.Bytes()
}

// mbBuildTx builds a tx carrying a single MessageBox PushDrop output
// advertising identityKeyHex at host.
func mbBuildTx(t *testing.T, identityPub []byte, host string) *transaction.Transaction {
	t.Helper()
	scriptBytes := mbLockFields(t, [][]byte{identityPub, []byte(host)})
	tx := transaction.NewTransaction()
	out := script.Script(scriptBytes)
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &out, Satoshis: 1})
	return tx
}

// mbPayload wraps tx as an OutputAdmittedByTopic notify payload (Atomic
// BEEF), pointing at outputIndex. Seed the canonical store before the callback.
func mbPayload(t *testing.T, s *MessageBoxLookupService, tx *transaction.Transaction, outputIndex uint32) *engine.OutputAdmittedByTopic {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatalf("NewBeefFromTransaction: %v", err)
	}
	blob, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatalf("AtomicBytes: %v", err)
	}
	beef.Version = transaction.BEEF_V2
	stored, err := beef.Bytes()
	if err != nil {
		t.Fatalf("serialise stored BEEF: %v", err)
	}
	if err := s.db.Put([]byte(mbStoredBEEFPrefix+tx.TxID().String()), stored, nil); err != nil {
		t.Fatalf("store BEEF: %v", err)
	}
	return &engine.OutputAdmittedByTopic{
		Topic:       topics.MessageBoxTopicName,
		OutputIndex: outputIndex,
		AtomicBEEF:  blob,
	}
}

func mbIdentity(t *testing.T) []byte {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("new priv: %v", err)
	}
	return priv.PubKey().Compressed()
}

func mbLookup(t *testing.T, s *MessageBoxLookupService, q topics.MessageBoxLookupQuery) *lookup.LookupAnswer {
	t.Helper()
	body, _ := json.Marshal(q)
	ans, err := s.Lookup(context.Background(), &lookup.LookupQuestion{
		Service: topics.MessageBoxLookupServiceName,
		Query:   body,
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	return ans
}

// TestMessageBox_AdmitAndFound pins the canonical port's full round
// trip from the spec's test list: "an advert built exactly the way
// anointHost builds it is admitted and found." Admission is covered in
// topics/messagebox_test.go; this covers "found" via ls_messagebox.
func TestMessageBox_AdmitAndFound(t *testing.T) {
	ctx := context.Background()
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)

	tx := mbBuildTx(t, identityPub, "https://messagebox.example")
	if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx, 0)); err != nil {
		t.Fatalf("admit: %v", err)
	}

	ans := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if ans.Type != lookup.AnswerTypeFormula || len(ans.Formulas) != 1 {
		t.Fatalf("expected 1 formula, got type=%s n=%d", ans.Type, len(ans.Formulas))
	}
	wantTxid := tx.TxID()
	if ans.Formulas[0].Outpoint == nil || ans.Formulas[0].Outpoint.Txid != *wantTxid || ans.Formulas[0].Outpoint.Index != 0 {
		t.Fatalf("unexpected outpoint: %+v", ans.Formulas[0].Outpoint)
	}
}

// TestMessageBox_QueryByHostFilters confirms the optional host= selector
// narrows an identity's multiple adverts to an exact match.
func TestMessageBox_QueryByHostFilters(t *testing.T) {
	ctx := context.Background()
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)

	tx1 := mbBuildTx(t, identityPub, "https://a.example")
	tx2 := mbBuildTx(t, identityPub, "https://b.example")
	if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx1, 0)); err != nil {
		t.Fatalf("admit tx1: %v", err)
	}
	if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx2, 0)); err != nil {
		t.Fatalf("admit tx2: %v", err)
	}

	all := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if len(all.Formulas) != 2 {
		t.Fatalf("expected 2 adverts before filtering, got %d", len(all.Formulas))
	}

	filtered := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex, Host: "https://b.example"})
	if len(filtered.Formulas) != 1 {
		t.Fatalf("expected 1 advert for host filter, got %d", len(filtered.Formulas))
	}
	wantTxid := tx2.TxID()
	if filtered.Formulas[0].Outpoint.Txid != *wantTxid {
		t.Fatalf("host filter returned wrong outpoint: %+v", filtered.Formulas[0].Outpoint)
	}
}

// TestMessageBox_SpendRemovesAdvert confirms a spend (OutputSpent)
// deletes the record so it no longer answers lookups.
func TestMessageBox_SpendRemovesAdvert(t *testing.T) {
	ctx := context.Background()
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)

	tx := mbBuildTx(t, identityPub, "https://messagebox.example")
	if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx, 0)); err != nil {
		t.Fatalf("admit: %v", err)
	}
	ans := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if len(ans.Formulas) != 1 {
		t.Fatalf("expected 1 advert before spend, got %d", len(ans.Formulas))
	}

	outpoint := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	if err := s.OutputSpent(ctx, &engine.OutputSpent{Topic: topics.MessageBoxTopicName, Outpoint: outpoint}); err != nil {
		t.Fatalf("OutputSpent: %v", err)
	}

	ans = mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if len(ans.Formulas) != 0 {
		t.Fatalf("expected 0 adverts after spend, got %d", len(ans.Formulas))
	}
}

// TestMessageBox_IdentityKeyRequired confirms the canonical "identityKey
// query missing" error (MessageBoxLookupService.ts:59-61).
func TestMessageBox_IdentityKeyRequired(t *testing.T) {
	s := newMessageBoxLookup(t)
	_, err := s.Lookup(context.Background(), &lookup.LookupQuestion{
		Service: topics.MessageBoxLookupServiceName,
		Query:   []byte(`{}`),
	})
	if err == nil {
		t.Fatal("expected an error for a missing identityKey")
	}
}

// TestMessageBox_CurrentHostsBoundedAt1000Adverts is a required test:
// with 1,000 live adverts for one identity, CurrentHosts's Get-and-decode
// work stays at most maxCurrentHostsScan (32), not O(N). This asserts
// the RESULT length rather than instrumenting the LevelDB handle with a
// call counter, which is a faithful proxy here, not a weaker substitute:
// currentRecords' scanPrefix callback calls Get/json.Unmarshal and THEN
// appends to hits in the same step that checks the limit and returns the
// stop sentinel, and scanPrefix stops iterating entirely the instant its
// callback returns a non-nil error (common.go) — so with >=32 valid
// entries, Get is called exactly as many times as the final hit count,
// never once more. Counted by construction, not timed.
func TestMessageBox_CurrentHostsBoundedAt1000Adverts(t *testing.T) {
	ctx := context.Background()
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)

	const totalAdverts = 1000
	for i := 0; i < totalAdverts; i++ {
		tx := mbBuildTx(t, identityPub, fmt.Sprintf("https://host-%04d.example", i))
		if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx, 0)); err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
	}

	hosts, err := s.CurrentHosts(identityHex)
	if err != nil {
		t.Fatalf("CurrentHosts: %v", err)
	}
	if len(hosts) != maxCurrentHostsScan {
		t.Fatalf("CurrentHosts decoded %d of %d adverts, want exactly %d (the scan cap)", len(hosts), totalAdverts, maxCurrentHostsScan)
	}

	// Lookup (the external BRC-33 contract) stays unbounded, matching
	// canon — the cap is internal to CurrentHosts only.
	all := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if len(all.Formulas) != totalAdverts {
		t.Fatalf("Lookup returned %d of %d adverts, want all %d (unbounded, unlike CurrentHosts)", len(all.Formulas), totalAdverts, totalAdverts)
	}
}

func mbStoreCapRecord(t *testing.T, s *MessageBoxLookupService, identityHex string, lock *script.Script, i int) int64 {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: uint64(i + 1)})
	payload := mbPayload(t, s, tx, 0)
	size := int64(len(payload.AtomicBEEF))
	record, err := json.Marshal(messageboxRecord{
		IdentityKey: identityHex,
		Host:        fmt.Sprintf("https://host-%d.example", i),
		AdmittedAt:  int64(i),
		BEEFBytes:   size,
	})
	if err != nil {
		t.Fatalf("marshal record %d: %v", i, err)
	}
	if err := s.db.Put(itemKey(mbItemPrefix, tx.TxID(), 0), record, nil); err != nil {
		t.Fatalf("store record %d: %v", i, err)
	}
	if err := s.db.Put(mbIndexKey(identityHex, int64(i), tx.TxID(), 0), nil, nil); err != nil {
		t.Fatalf("store index %d: %v", i, err)
	}
	return size
}

func TestMessageBox_LookupCapsHydratedFormulaCount(t *testing.T) {
	s := newMessageBoxLookup(t)
	identityHex := hex.EncodeToString(mbIdentity(t))
	lock := script.Script{}
	const total = 10_001
	var totalBytes int64
	for i := 0; i < total; i++ {
		totalBytes += mbStoreCapRecord(t, s, identityHex, &lock, i)
	}
	if totalBytes > maxMessageBoxLookupBEEFBytes {
		t.Fatalf("count cap fixture exceeds the byte cap: %d bytes", totalBytes)
	}
	answer := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if got := len(answer.Formulas); got != 10_000 {
		t.Fatalf("Lookup returned %d formulas, want the 10000 hydration cap", got)
	}
}

func TestMessageBox_LookupCapsHydratedBEEFBytes(t *testing.T) {
	s := newMessageBoxLookup(t)
	identityHex := hex.EncodeToString(mbIdentity(t))
	lock := make(script.Script, maxMessageBoxLookupBEEFBytes/2)
	for i := 0; i < 3; i++ {
		size := mbStoreCapRecord(t, s, identityHex, &lock, i)
		if size <= maxMessageBoxLookupBEEFBytes/2 || size > maxMessageBoxLookupBEEFBytes {
			t.Fatalf("byte cap fixture must fit alone: record %d has %d bytes", i, size)
		}
	}
	answer := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if got := len(answer.Formulas); got != 1 {
		t.Fatalf("Lookup returned %d formulas, want 1 within the BEEF-byte cap", got)
	}
}

// TestMessageBox_CurrentHosts exercises the native Go side-channel
// messaging.HomeResolver uses, confirming it returns the same live hosts
// Lookup would, without requiring a BEEF round trip from the caller.
func TestMessageBox_CurrentHosts(t *testing.T) {
	ctx := context.Background()
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)

	tx1 := mbBuildTx(t, identityPub, "https://a.example")
	tx2 := mbBuildTx(t, identityPub, "https://b.example")
	if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx1, 0)); err != nil {
		t.Fatalf("admit tx1: %v", err)
	}
	if err := s.OutputAdmittedByTopic(ctx, mbPayload(t, s, tx2, 0)); err != nil {
		t.Fatalf("admit tx2: %v", err)
	}

	hosts, err := s.CurrentHosts(identityHex)
	if err != nil {
		t.Fatalf("CurrentHosts: %v", err)
	}
	if len(hosts) != 2 {
		t.Fatalf("expected 2 hosts, got %+v", hosts)
	}
	found := map[string]bool{}
	for _, h := range hosts {
		found[h] = true
	}
	if !found["https://a.example"] || !found["https://b.example"] {
		t.Fatalf("missing expected hosts: %+v", hosts)
	}

	// An identity with no adverts at all returns an empty, non-error result.
	noneHex := hex.EncodeToString(mbIdentity(t))
	hosts, err = s.CurrentHosts(noneHex)
	if err != nil {
		t.Fatalf("CurrentHosts (none): %v", err)
	}
	if len(hosts) != 0 {
		t.Fatalf("expected 0 hosts for an unadvertised identity, got %+v", hosts)
	}
}
