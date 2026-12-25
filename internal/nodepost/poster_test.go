package nodepost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type postTest struct {
	tip              uint32
	roots            map[uint32]chainhash.Hash
	proofs           map[string][]byte
	coin, competitor string
	posts            [][]byte
	merged, retired  []string
	mergeErr         error
	status           OriginalStatus // the offline status check's answer
	statusAsked      []string
}

func (n *postTest) CurrentHeight(context.Context) (uint32, error) { return n.tip, nil }
func (n *postTest) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	return n.roots[height] == *root, nil
}
func (n *postTest) PinRootAtDepth(ctx context.Context, root *chainhash.Hash, height, minimum uint32) func() {
	if ctx.Err() != nil || height == 0 || height > n.tip || n.tip-height+1 < minimum || n.roots[height] != *root {
		return nil
	}
	return func() {}
}
func (n *postTest) FetchBEEFQuiet(_ context.Context, id string) ([]byte, string, error) {
	return n.proofs[id], "fixture", nil
}
func (n *postTest) OriginalStatus(_ context.Context, txid string) OriginalStatus {
	n.statusAsked = append(n.statusAsked, txid)
	return n.status
}
func (n *postTest) Check(_ context.Context, coin string) (bool, string, error) {
	return coin == n.coin && n.competitor != "", n.competitor, nil
}
func (n *postTest) CheckUnspentEverywhere(ctx context.Context, coin, _ string) bool {
	spent, _, err := n.Check(ctx, coin)
	return err == nil && !spent
}
func (n *postTest) BroadcastBEEFThroughWalk(_ context.Context, data []byte) (*txrelay.BroadcastResult, error) {
	n.posts = append(n.posts, data)
	return &txrelay.BroadcastResult{Accepted: true, AlreadyKnown: true}, nil
}
func (*postTest) SnapshotChange(context.Context, Candidate) ([]Change, error) {
	return []Change{{Index: 0, Prefix: "fixture", Suffix: "fixture"}}, nil
}
func (n *postTest) MergeMined(ctx context.Context, c Candidate, data []byte, pin ProofPin) error {
	tx, err := atomicSubject(data)
	if err != nil || tx.MerklePath == nil || tx.TxID().String() != c.TxID {
		return ErrInput
	}
	release := pin(ctx)
	if release == nil {
		return ErrProofMoved
	}
	defer release()
	n.merged = append(n.merged, c.TxID)
	return n.mergeErr
}
func (n *postTest) RetireConflict(ctx context.Context, c Candidate, competitor string, pin ProofPin) error {
	release := pin(ctx)
	if release == nil {
		return ErrProofMoved
	}
	defer release()
	n.retired = append(n.retired, c.TxID+":"+competitor)
	return nil
}
func (n *postTest) deps() Dependencies {
	return Dependencies{Headers: n, Proofs: n, Spends: n, Status: n, Broadcaster: n, Wallet: n}
}

func signedFixture(t *testing.T, output byte, parentByte byte) Candidate {
	t.Helper()
	parent := transaction.NewTransaction()
	parent.Inputs = []*transaction.TransactionInput{{
		SourceTXID: &chainhash.Hash{parentByte}, SourceTxOutIndex: 1, UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE}),
	}}
	parent.Outputs = []*transaction.TransactionOutput{{Satoshis: 1000, LockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	parentID := parent.TxID()
	parent.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{
		{Hash: parentID, Txid: new(true)},
	}})
	tx := transaction.NewTransaction()
	tx.Inputs = []*transaction.TransactionInput{{
		SourceTXID: parentID, UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE}),
	}}
	tx.Inputs[0].SourceTransaction = parent
	tx.Outputs = []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{output})}}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	return Candidate{TxID: tx.TxID().String(), Signed: beef, Reference: fmt.Sprint(output),
		Funding: []string{(transaction.Outpoint{Txid: *parentID}).String()}}
}

func setProof(t *testing.T, n *postTest, c Candidate, height uint32, valid bool) {
	t.Helper()
	tx, err := atomicSubject(c.Signed)
	if err != nil {
		t.Fatal(err)
	}
	id := tx.TxID()
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{Hash: id, Txid: new(true)}}})
	n.proofs[c.TxID], err = tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if valid {
		n.roots[height] = *id
	}
}

func newPostTest() *postTest {
	return &postTest{tip: 10, roots: make(map[uint32]chainhash.Hash), proofs: make(map[string][]byte), status: StatusClean}
}

func submitFixture(t *testing.T, p *Poster, c Candidate) {
	t.Helper()
	got, err := p.Submit(t.Context(), "tm_fixture", c.Signed, c.Reference, c.Funding)
	if err != nil || got != c.TxID {
		t.Fatalf("submit %s: %v", got, err)
	}
}

func processFixture(t *testing.T, p *Poster) {
	t.Helper()
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestNodePostDurableFirstAndRestart(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	c := signedFixture(t, 1, 1)
	p.sync.file = func(*os.File) error { return os.ErrPermission }
	if id, err := p.Submit(t.Context(), "tm_fixture", c.Signed, c.Reference, c.Funding); id != "" || !errors.Is(err, ErrNotWritten) {
		t.Fatalf("failed first write: %q %v", id, err)
	}
	processFixture(t, p)
	if len(n.posts) != 0 {
		t.Fatal("posted before first save")
	}
	p.sync = diskSync
	submitFixture(t, p, c)
	if len(n.posts) != 0 {
		t.Fatal("fixture did not simulate stop before processing")
	}
	p = Open(dir, 0, n.deps())
	processFixture(t, p)
	if len(n.posts) != 1 || !bytes.Equal(n.posts[0], c.Signed) {
		t.Fatal("restart did not post original bytes")
	}
	if s, pending, err := p.Status("tm_fixture"); err != nil || !pending || s.TxID != c.TxID {
		t.Fatalf("restart: %+v pending=%t error=%v", s, pending, err)
	}
	other := signedFixture(t, 2, 2)
	if _, err := p.Submit(t.Context(), "tm_fixture", other.Signed, other.Reference, other.Funding); err != ErrPending {
		t.Fatalf("duplicate key: %v", err)
	}
}

func TestNodePostWalkAlreadyKnownAndRepost(t *testing.T) {
	n, c := newPostTest(), signedFixture(t, 1, 1)
	var first, next atomic.Int32
	offline := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer offline.Close()
	known := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"txid":%q,"error":{"code":-27,"message":"already known"}}`, c.TxID)
	}))
	defer known.Close()
	arc := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{{Kind: "arc", URL: offline.URL}, {Kind: txrelay.BroadcasterBitails, URL: known.URL}})
	deps := n.deps()
	b := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	deps.Broadcaster = b
	p := Open(t.TempDir(), 0, deps)
	submitFixture(t, p, c)
	processFixture(t, p)
	processFixture(t, p)
	if first.Load() != 1 || next.Load() != 1 {
		t.Fatalf("first block endpoint calls %d, %d", first.Load(), next.Load())
	}
	if _, admitted := b.Mempool().Get(c.TxID); !admitted {
		t.Fatal("exact-txid already-known response did not count as admission")
	}
	for range 2 {
		n.tip++
		processFixture(t, p)
	}
	if next.Load() != 3 || !p.Pending("tm_fixture") {
		t.Fatalf("repost calls %d, pending=%v", next.Load(), p.Pending("tm_fixture"))
	}
}

func TestNodePostReadbackAndAlarm(t *testing.T) {
	n, c := newPostTest(), signedFixture(t, 1, 1)
	p := Open(t.TempDir(), 2, n.deps())
	submitFixture(t, p, c)
	if rows := p.Doctor(11); len(rows) != 0 {
		t.Fatal(rows)
	}
	rows := p.Doctor(12)
	want := map[string]any{"topic": "tm_fixture", "txid": c.TxID, "coin": c.Funding[0], "blocks": uint32(2)}
	if len(rows) != 1 || !reflect.DeepEqual(rows[0].Fields, want) || !p.Pending("tm_fixture") {
		t.Fatalf("alarm: %+v", rows)
	}
	setProof(t, n, c, 10, true)
	n.mergeErr = errors.New("change not selectable")
	processFixture(t, p)
	if rows := p.Doctor(10); len(rows) != 1 || rows[0].Code != "wallet_readback_failed" || !p.Pending("tm_fixture") {
		t.Fatalf("readback alarm: %+v", rows)
	}
	n.mergeErr = nil
	processFixture(t, p)
	if len(n.merged) != 2 || p.Pending("tm_fixture") {
		t.Fatal("successful readback did not retire")
	}
}

func TestNodePostCompetitorRequiresProofDepthAndInput(t *testing.T) {
	n, c, other, unrelated := newPostTest(), signedFixture(t, 1, 1), signedFixture(t, 2, 1), signedFixture(t, 3, 2)
	p := Open(t.TempDir(), 0, n.deps())
	submitFixture(t, p, c)
	n.coin, n.competitor = c.Funding[0], other.TxID
	setProof(t, n, other, 5, false)
	processFixture(t, p)
	n.competitor = unrelated.TxID
	setProof(t, n, unrelated, 5, true)
	processFixture(t, p)
	n.competitor = other.TxID
	setProof(t, n, other, 11, true)
	for n.tip = 11; n.tip <= 15; n.tip++ {
		processFixture(t, p)
	}
	if len(n.retired) != 0 || !p.Pending("tm_fixture") {
		t.Fatal("hint, wrong input or shallow proof retired original")
	}
	processFixture(t, p)
	if !reflect.DeepEqual(n.retired, []string{c.TxID + ":" + other.TxID}) || p.Pending("tm_fixture") {
		t.Fatalf("retired: %v", n.retired)
	}
}

func TestNodePostJournalDamageAndRestore(t *testing.T) {
	n, c := newPostTest(), signedFixture(t, 1, 1)
	dir := t.TempDir()
	p := Open(dir, 0, n.deps())
	submitFixture(t, p, c)
	path := filepath.Join(dir, journalName)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("journal mode: %v %v", info, err)
	}
	over := journal{Version: journalVersion}
	for i := range EntryCap + 1 {
		over.Entries = append(over.Entries, postingRecord(fmt.Sprintf("tm_%d", i), 10, signedFixture(t, 1, byte(i+1))))
	}
	overEntries, err := json.Marshal(over)
	if err != nil {
		t.Fatal(err)
	}
	overBytes := append(bytes.Clone(good), bytes.Repeat([]byte(" "), ByteCap-len(good)+1)...)

	for name, bad := range map[string][]byte{
		"duplicate": bytes.Replace(good, []byte(`"version":2`), []byte(`"version":2,"version":2`), 1),
		"unknown":   bytes.Replace(good, []byte(`"version":2`), []byte(`"version":2,"typo":1`), 1),
		"txid":      bytes.Replace(good, []byte(c.TxID), []byte(strings.Repeat("0", 64)), 1),
		"progress":  bytes.Replace(good, []byte(`"started":10`), []byte(`"started":0`), 1),
		"truncated": good[:len(good)-1],
		"entries":   overEntries,
		"bytes":     overBytes,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, bad, 0600); err != nil {
				t.Fatal(err)
			}
			other := signedFixture(t, 2, 2)
			_, err := p.Submit(t.Context(), "tm_other", other.Signed, other.Reference, other.Funding)
			rows := p.Doctor(n.tip)
			if err != ErrNotWritten || !errors.Is(p.Process(t.Context()), ErrDurability) ||
				!p.Pending("tm_other") || len(rows) != 1 || rows[0].Code != "journal_blocked" || len(n.posts) != 0 {
				t.Fatalf("damaged journal accepted or hidden: %v %+v", err, rows)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, bad) {
				t.Fatalf("damaged file changed: %v", err)
			}
		})
	}
	if err := os.WriteFile(path, good, 0600); err != nil {
		t.Fatal(err)
	}
	processFixture(t, p)
	if len(n.posts) != 1 || !bytes.Equal(n.posts[0], c.Signed) {
		t.Fatal("restored journal did not resume")
	}
}

func TestNodePostOfflineFailureBlocksUntilInspected(t *testing.T) {
	n, c := newPostTest(), signedFixture(t, 1, 1)
	dir := t.TempDir()
	p := Open(dir, 0, n.deps())
	submitFixture(t, p, c)
	n.tip += DefaultAlarmBlocks
	lock, err := LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	var attempted bool
	_, err = p.ReplaceOffline(t.Context(), lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		return func(context.Context, func(*Candidate) error) (Candidate, error) {
			attempted = true
			if !RecoveryInterrupted(dir) {
				t.Fatal("replacement release ran before the recovery marker")
			}
			return Candidate{}, errors.New("test interrupted after release")
		}, nil
	})
	if !attempted || err != ErrOffline || !RecoveryInterrupted(dir) {
		t.Fatalf("replacement failure lost the guard: %v", err)
	}
	reopened := Open(dir, 0, n.deps())
	rows := reopened.Doctor(n.tip)
	if !reopened.Pending("tm_fixture") || reopened.Process(t.Context()) != ErrOffline ||
		len(rows) != 1 || rows[0].Code != "recovery_interrupted" || len(n.posts) != 0 {
		t.Fatalf("unfenced recovery: %+v", rows)
	}
}
