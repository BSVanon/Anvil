package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const mintTestInterval = 30 * time.Minute

// mintFixture is a gate with a controllable clock, repair flag and wallet
// verdicts.
type mintFixture struct {
	t        *testing.T
	dir      string
	gate     *advertMintGate
	clock    time.Time
	repair   bool
	verdicts map[string]wallet.TxVerdict
	reads    int
	logs     *bytes.Buffer
}

func newMintFixture(t *testing.T, dir string) *mintFixture {
	f := &mintFixture{t: t, dir: dir, clock: time.Unix(1_800_000_000, 0), verdicts: map[string]wallet.TxVerdict{}, logs: &bytes.Buffer{}}
	f.gate = f.open()
	return f
}

// sources are the fixture's wallet facts.
func (f *mintFixture) sources() *mintSources {
	return &mintSources{
		repairActive: func() bool { return f.repair },
		verdict: func(_ context.Context, txid string) (wallet.TxVerdict, error) {
			f.reads++
			return f.verdicts[txid], nil
		},
	}
}

// open builds a gate over the fixture's dir, as a restart does.
func (f *mintFixture) open() *advertMintGate {
	return newAdvertMintGateAt(f.dir, mintTestInterval, f.sources(), slog.New(slog.NewTextHandler(f.logs, nil)), func() time.Time { return f.clock })
}

func (f *mintFixture) advance(d time.Duration) { f.clock = f.clock.Add(d) }

// mintBeef returns a tagged BEEF whose subject tx is distinct per n.
func mintBeef(t *testing.T, n uint64) (overlay.TaggedBEEF, string) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = uint32(n)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return overlay.TaggedBEEF{Beef: raw}, tx.TxID().String()
}

var oneAdvert = []*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_a"}}

func (f *mintFixture) mint(n uint64) string {
	f.t.Helper()
	tagged, txid := mintBeef(f.t, n)
	f.gate.RecordCreate(tagged, oneAdvert)
	return txid
}

// wantBlockedUntil checks the gate refuses just before at and allows at it.
func (f *mintFixture) wantBlockedUntil(at time.Time) {
	f.t.Helper()
	f.clock = at.Add(-time.Second)
	if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
		f.t.Fatalf("one second before %v the gate allowed a mint: %v", at, err)
	}
	f.clock = at
	if err := f.gate.Allow(); err != nil {
		f.t.Fatalf("at %v the gate still refused: %v", at, err)
	}
}

func TestMintGateBlocksWhileRepairActiveAndOpensWhenItEnds(t *testing.T) {
	f := newMintFixture(t, "")
	f.repair = true
	if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
		t.Fatalf("repair active: %v", err)
	}
	f.repair = false
	if err := f.gate.Allow(); err != nil {
		t.Fatalf("repair ended: %v", err)
	}
	var nilGate *advertMintGate
	if nilGate.Allow() != nil {
		t.Fatal("a nil gate must never block")
	}
}

func TestMintGateWithoutRepairSourceNeverBlocksOnRepair(t *testing.T) {
	g := newAdvertMintGate("", mintTestInterval, nil, nil)
	if err := g.Allow(); err != nil {
		t.Fatalf("no wallet: %v", err)
	}
}

func TestMintGatePendingMintBlocksOnlyWhileYoungerThanTwiceTheInterval(t *testing.T) {
	f := newMintFixture(t, "")
	start := f.clock
	f.mint(1) // the wallet reports it pending (no verdict recorded)
	f.wantBlockedUntil(start.Add(2 * mintTestInterval))
	if f.gate.st.Streak != 0 {
		t.Fatalf("an aged-out pending mint changed the streak: %d", f.gate.st.Streak)
	}
}

func TestMintGateBackoffDoublesToTheCapOnCreateErrors(t *testing.T) {
	f := newMintFixture(t, "")
	want := []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour, 24 * time.Hour}
	for i, wait := range want {
		failedAt := f.clock
		f.gate.RecordCreateFailure()
		f.wantBlockedUntil(failedAt.Add(wait))
		if f.gate.st.Streak != i+1 {
			t.Fatalf("streak = %d, want %d", f.gate.st.Streak, i+1)
		}
	}
}

func TestMintGateBackoffDoublesOnSubmitErrorAndOnWalletFailedVerdict(t *testing.T) {
	f := newMintFixture(t, "")
	start := f.clock
	txid := f.mint(1)
	f.gate.RecordSubmitFailure(txid)
	f.gate.RecordSubmitFailure(txid) // the same mint counts once
	if f.gate.st.Streak != 1 {
		t.Fatalf("submit error streak = %d, want 1", f.gate.st.Streak)
	}
	// Pending for 2 x interval, which also covers the 1 x interval backoff.
	f.wantBlockedUntil(start.Add(2 * mintTestInterval))

	// A mint the wallet later fails: counted once, doubling to 2 x interval.
	txid = f.mint(2)
	f.verdicts[txid] = wallet.TxVerdictFailed
	failedAt := f.clock
	if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
		t.Fatalf("failed mint: %v", err)
	}
	if f.gate.st.Streak != 2 {
		t.Fatalf("failed verdict streak = %d, want 2", f.gate.st.Streak)
	}
	f.wantBlockedUntil(failedAt.Add(2 * mintTestInterval))
	f.gate.Allow()
	if f.gate.st.Streak != 2 {
		t.Fatalf("the failed verdict counted twice: %d", f.gate.st.Streak)
	}
	// A failed verdict after a submit error does not count the mint twice.
	txid = f.mint(3)
	f.gate.RecordSubmitFailure(txid)
	f.verdicts[txid] = wallet.TxVerdictFailed
	f.advance(24 * time.Hour)
	f.gate.Allow()
	if f.gate.st.Streak != 3 {
		t.Fatalf("submit error then failed verdict streak = %d, want 3", f.gate.st.Streak)
	}
}

func TestMintGateUnreadableCreateCountsAsFailure(t *testing.T) {
	f := newMintFixture(t, "")
	f.gate.RecordCreate(overlay.TaggedBEEF{Beef: []byte("minted")}, oneAdvert)
	if f.gate.st.Streak != 1 || len(f.gate.st.Mints) != 0 {
		t.Fatalf("unreadable create: %+v", f.gate.st)
	}
}

func TestMintGateStreakResetsOnlyWhenAdvertisementIsStored(t *testing.T) {
	f := newMintFixture(t, "")
	f.gate.RecordCreateFailure()
	f.gate.RecordCreateFailure()
	f.advance(24 * time.Hour)
	txid := f.mint(1) // a successful create and submit: not yet a success
	if f.gate.st.Streak != 2 {
		t.Fatalf("a created mint reset the streak: %d", f.gate.st.Streak)
	}
	f.advance(3 * mintTestInterval)
	if err := f.gate.Allow(); err != nil || f.gate.st.Streak != 2 {
		t.Fatalf("pending mint aged out: err=%v streak=%d", err, f.gate.st.Streak)
	}
	f.verdicts[txid] = wallet.TxVerdictCompleted
	reads := f.reads
	if err := f.gate.Allow(); err != nil || f.gate.st.Streak != 2 || f.gate.st.NextAllowed.IsZero() {
		t.Fatalf("wallet completion changed the backoff: err=%v state=%+v", err, f.gate.st)
	}
	f.gate.Allow()
	if f.reads != reads+1 {
		t.Fatalf("wallet reads = %d after the first, want one read per mint", f.reads-reads)
	}
	f.gate.RecordSubmitSuccess(txid)
	if f.gate.st.Streak != 0 || !f.gate.st.NextAllowed.IsZero() {
		t.Fatalf("stored mint did not clear the backoff: %+v", f.gate.st)
	}
}

func TestMintGateStateSurvivesARestartAndACorruptFileIsFresh(t *testing.T) {
	dir := t.TempDir()
	f := newMintFixture(t, dir)
	f.gate.RecordCreateFailure()
	f.gate.RecordCreateFailure()
	next := f.gate.st.NextAllowed
	txid := f.mint(1)

	again := f.open()
	if again.st.Streak != 2 || !again.st.NextAllowed.Equal(next) || len(again.st.Mints) != 1 || again.st.Mints[0].TxID != txid {
		t.Fatalf("restart lost state: %+v", again.st)
	}

	path := filepath.Join(dir, mintStateFile)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.logs.Reset()
	fresh := f.open()
	if !reflect.DeepEqual(fresh.st, mintState{}) {
		t.Fatalf("corrupt file did not give a fresh state: %+v", fresh.st)
	}
	if n := strings.Count(f.logs.String(), "level=WARN"); n != 1 {
		t.Fatalf("corrupt file logged %d warnings, want 1: %s", n, f.logs.String())
	}
	if !reflect.DeepEqual(f.open().st, mintState{}) {
		t.Fatal("a missing file must be a fresh state")
	}
}

func TestMintGateLogsStateChangesOnceAndNoTxids(t *testing.T) {
	f := newMintFixture(t, "")
	f.repair = true
	for range 3 {
		f.gate.Allow()
	}
	f.repair = false
	f.gate.Allow()
	f.gate.Allow()
	out := f.logs.String()
	if strings.Count(out, "paused") != 1 || strings.Count(out, "allowed again") != 1 {
		t.Fatalf("expected one pause and one resume line:\n%s", out)
	}
	txid := f.mint(1)
	f.gate.RecordSubmitFailure(txid)
	f.gate.Allow()
	if strings.Contains(f.logs.String(), txid) {
		t.Fatal("a txid was logged at Info or Warn")
	}
}
