package v3engine

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// newTestEngine wires every Anvil canonical piece into a fresh engine
// backed by tmp-dir LevelDB instances + an Anvil header store with PoW
// validation disabled. The header store holds genesis plus the block
// overlaytest.SeedFundingBlock adds: the test transactions we submit are
// unmined and spend overlaytest's funding output, whose BUMP the store
// must accept for spv.Verify to pass.
func newTestEngine(t *testing.T) (*engine.Engine, *leveldb.DB) {
	t.Helper()
	return newTestEngineWith(t, nil)
}

// newTestEngineWith is newTestEngine with a hook to adjust the Config.
func newTestEngineWith(t *testing.T, mutate func(*Config)) (*engine.Engine, *leveldb.DB) {
	t.Helper()
	root := t.TempDir()

	storageDir := filepath.Join(root, "storage-ldb")
	storageDB, err := leveldb.OpenFile(storageDir, nil)
	if err != nil {
		t.Fatalf("open storage db: %v", err)
	}
	t.Cleanup(func() { _ = storageDB.Close() })

	hdrDir := filepath.Join(root, "headers")
	hdrStore, err := headers.NewTestStore(hdrDir)
	if err != nil {
		t.Fatalf("open headers store: %v", err)
	}
	t.Cleanup(func() { _ = hdrStore.Close() })
	overlaytest.SeedFundingBlock(t, hdrStore)

	cfg := &Config{
		Storage:      anvilstorage.New(storageDB),
		HeadersStore: hdrStore,
		LookupDB:     storageDB,
		HostingURL:   "https://anvil.test",
	}
	if mutate != nil {
		mutate(cfg)
	}
	bootTestIdentityLookup(t, cfg)
	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("v3engine.New: %v", err)
	}
	return eng, cfg.LookupDB
}

func bootTestIdentityLookup(t *testing.T, cfg *Config) {
	t.Helper()
	if !BuiltinTopicEnabled(cfg.BuiltinTopics, topics.IdentityTopicName) {
		return
	}
	if cfg.IdentityLookup == nil {
		service, err := lookups.NewIdentityLookupService(cfg.Storage, cfg.LookupDB)
		if err != nil {
			t.Fatal(err)
		}
		cfg.IdentityLookup = service
	}
	overlaytest.BootIdentityLookup(t, cfg.IdentityLookup)
}

// buildUHRPTaggedBEEF assembles a TaggedBEEF carrying a one-output tx whose
// locking script is a real BRC-26 UHRP advertisement for the given content
// hash. The tx spends overlaytest's merkle-proven funding output, so it passes
// spv.Verify. atomic=true emits Atomic BEEF; atomic=false emits V1 BEEF
// (0x0100BEEF) — the wire form standard SDKs send — and both must submit +
// index identically.
func buildUHRPTaggedBEEF(t *testing.T, contentHashHex, url, contentType string, atomic bool) overlay.TaggedBEEF {
	t.Helper()
	hashBytes, err := hex.DecodeString(contentHashHex)
	if err != nil || len(hashBytes) != 32 {
		t.Fatalf("bad hash hex: %v", err)
	}
	scriptBytes := []byte{0x00, 0x6a, byte(len(topics.UHRPProtocolID))}
	scriptBytes = append(scriptBytes, []byte(topics.UHRPProtocolID)...)
	scriptBytes = append(scriptBytes, byte(len(hashBytes)))
	scriptBytes = append(scriptBytes, hashBytes...)
	if url != "" {
		scriptBytes = append(scriptBytes, byte(len(url)))
		scriptBytes = append(scriptBytes, []byte(url)...)
	}
	if contentType != "" {
		scriptBytes = append(scriptBytes, byte(len(contentType)))
		scriptBytes = append(scriptBytes, []byte(contentType)...)
	}

	s := script.Script(scriptBytes)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &s, Satoshis: 0})
	return overlay.TaggedBEEF{
		Beef:   encodeFixtureBEEF(t, tx, atomic),
		Topics: []string{topics.UHRPTopicName},
	}
}

// encodeFixtureBEEF serializes tx with its ancestry: Atomic BEEF when atomic
// is true, otherwise V1 BEEF (0x0100BEEF) via tx.BEEF(). beef.Bytes() would
// emit V2, because NewBeefFromTransaction builds a V2 Beef.
func encodeFixtureBEEF(t *testing.T, tx *transaction.Transaction, atomic bool) []byte {
	t.Helper()
	var (
		blob []byte
		err  error
	)
	if atomic {
		var beef *transaction.Beef
		if beef, err = transaction.NewBeefFromTransaction(tx); err != nil {
			t.Fatalf("NewBeefFromTransaction: %v", err)
		}
		blob, err = beef.AtomicBytes(tx.TxID())
	} else {
		blob, err = tx.BEEF()
	}
	if err != nil {
		t.Fatalf("encode beef (atomic=%v): %v", atomic, err)
	}
	if !atomic && binary.LittleEndian.Uint32(blob) != transaction.BEEF_V1 {
		t.Fatalf("expected a V1 BEEF prefix, got %x", blob[:4])
	}
	return blob
}

// TestEngine_SubmitAndLookupUHRP verifies that a real UHRP-bearing transaction
// routed through engine.Submit reaches
// both the topic adapter and the lookup service, and engine.Lookup then
// resolves the lookup's formula via the storage adapter back to a fully
// hydrated OutputListItem. This exercises the full storage + topic +
// lookup wiring in one shot.
func TestEngine_SubmitAndLookupUHRP(t *testing.T) {
	eng, _ := newTestEngine(t)

	const hashHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tagged := buildUHRPTaggedBEEF(t, hashHex, "https://example.test/a", "image/png", true)

	steak, err := eng.Submit(context.Background(), tagged, engine.SubmitModeHistorical, nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if steak == nil {
		t.Fatalf("nil steak")
	}
	if inst, ok := steak[topics.UHRPTopicName]; !ok || inst == nil || len(inst.OutputsToAdmit) != 1 || inst.OutputsToAdmit[0] != 0 {
		t.Fatalf("expected UHRP admit output 0, got %+v", inst)
	}

	q, err := json.Marshal(topics.UHRPLookupQuery{ContentHash: hashHex})
	if err != nil {
		t.Fatalf("marshal query: %v", err)
	}
	answer, err := eng.Lookup(context.Background(), &lookup.LookupQuestion{
		Service: topics.UHRPLookupServiceName,
		Query:   q,
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if answer.Type != lookup.AnswerTypeOutputList {
		t.Fatalf("expected output-list (engine hydrates formulas), got %s", answer.Type)
	}
	if len(answer.Outputs) != 1 {
		t.Fatalf("expected 1 hydrated output, got %d", len(answer.Outputs))
	}
	if len(answer.Outputs[0].Beef) == 0 {
		t.Fatalf("expected BEEF hydrated by engine, got empty")
	}
}

// TestEngine_SelfTest_SubmitLookupV1BEEF is the release-gate SELF-TEST: it drives
// a real V1 BEEF (0x0100BEEF — the wire format standard SDKs send) all the way
// through engine.Submit → admit → lookup-notify → index → engine.Lookup and
// asserts the round-trip resolves. This is the exact pipeline that failed
// silently in the v3.2.8 atomic-only-parse bug; a regression here fails the build
// before it can reach a node. Complements the runtime error-gate
// (internal/overlay/health, surfaced via /status + `anvil doctor`), which is the
// live detector; this is the pre-ship detector.
func TestEngine_SelfTest_SubmitLookupV1BEEF(t *testing.T) {
	eng, _ := newTestEngine(t)

	const hashHex = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tagged := buildUHRPTaggedBEEF(t, hashHex, "https://example.test/v1", "image/png", false) // V1 BEEF

	steak, err := eng.Submit(context.Background(), tagged, engine.SubmitModeHistorical, nil)
	if err != nil {
		t.Fatalf("submit V1 BEEF: %v", err)
	}
	if inst, ok := steak[topics.UHRPTopicName]; !ok || inst == nil || len(inst.OutputsToAdmit) != 1 {
		t.Fatalf("expected UHRP admit of the V1 submit, got %+v", inst)
	}

	q, err := json.Marshal(topics.UHRPLookupQuery{ContentHash: hashHex})
	if err != nil {
		t.Fatalf("marshal query: %v", err)
	}
	answer, err := eng.Lookup(context.Background(), &lookup.LookupQuestion{
		Service: topics.UHRPLookupServiceName,
		Query:   q,
	})
	if err != nil {
		t.Fatalf("lookup after V1 submit: %v", err)
	}
	if answer.Type != lookup.AnswerTypeOutputList || len(answer.Outputs) != 1 {
		t.Fatalf("V1 submit did not round-trip to lookup (type=%s n=%d) — the submit→index→lookup pipeline is broken", answer.Type, len(answer.Outputs))
	}
}

// TestEngine_ListsRegisteredServices verifies the engine surfaces both
// the four topic managers and the four lookup services that the wiring
// registers, with the canonical names. This is the smoke test for
// /listTopicManagers + /listLookupServiceProviders before they have
// HTTP handlers.
func TestEngine_ListsRegisteredServices(t *testing.T) {
	eng, _ := newTestEngine(t)

	wantTopics := []string{
		topics.UHRPTopicName,
		topics.UMPTopicName,
		topics.IdentityTopicName,
		topics.KVStoreTopicName,
		topics.MessageBoxTopicName,
	}
	tms := eng.ListTopicManagers()
	for _, name := range wantTopics {
		md, ok := tms[name]
		if !ok || md == nil {
			t.Fatalf("missing topic manager %q in registry: keys=%v", name, mapKeys(tms))
		}
		if !strings.EqualFold(md.Name, name) {
			t.Fatalf("topic %q metadata Name=%q mismatch", name, md.Name)
		}
	}

	wantServices := []string{
		topics.UHRPLookupServiceName,
		topics.UMPLookupServiceName,
		topics.IdentityLookupServiceName,
		topics.KVStoreLookupServiceName,
		topics.MessageBoxLookupServiceName,
	}
	lss := eng.ListLookupServiceProviders()
	for _, name := range wantServices {
		md, ok := lss[name]
		if !ok || md == nil {
			t.Fatalf("missing lookup service %q in registry: keys=%v", name, mapKeys(lss))
		}
		if !strings.EqualFold(md.Name, name) {
			t.Fatalf("service %q metadata Name=%q mismatch", name, md.Name)
		}
	}
}

// TestNew_RejectsNilConfig asserts the constructor's loud-fail guards
// fire on missing required inputs so caller boot-time mistakes show up
// at startup rather than as nil-deref panics on first /submit.
func TestNew_RejectsNilConfig(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Fatalf("expected error for nil config")
	}
	if _, err := New(&Config{}); err == nil {
		t.Fatalf("expected error for empty config")
	}
}

func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
