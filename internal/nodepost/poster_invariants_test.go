package nodepost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

type noChangeWallet struct{ *postTest }

func (noChangeWallet) SnapshotChange(context.Context, Candidate) ([]Change, error) { return nil, nil }

func TestNodePostRejectsNoChange(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	deps := n.deps()
	deps.Wallet = noChangeWallet{n}
	p := Open(dir, 0, deps)
	c := signedFixture(t, 1, 1)
	id, err := p.Submit(t.Context(), "tm_fixture", c.Signed, c.Reference, c.Funding)
	if id != "" || err == nil || err.Error() != "nodepost_no_change" {
		t.Fatalf("no change: %q %v", id, err)
	}
	processFixture(t, p)
	if _, err := os.Stat(filepath.Join(dir, journalName)); !errors.Is(err, fs.ErrNotExist) || len(n.posts) != 0 {
		t.Fatalf("no-change action was saved or posted: %v", err)
	}
}

func TestNodePostJournalRequiresStoredChange(t *testing.T) {
	for _, candidate := range []string{"original", "replacement"} {
		t.Run(candidate, func(t *testing.T) {
			n, dir := newPostTest(), t.TempDir()
			p := Open(dir, 0, n.deps())
			submitFixture(t, p, signedFixture(t, 1, 1))
			path := filepath.Join(dir, journalName)
			j, err := readJournal(path)
			if err != nil {
				t.Fatal(err)
			}
			if candidate == "original" {
				j.Entries[0].Original.Change = nil
			} else {
				replacement := signedFixture(t, 2, 1)
				j.Entries[0].Replacement = &replacement
			}
			if err := saveJournal(path, j); err != nil {
				t.Fatal(err)
			}
			p = Open(dir, 0, n.deps())
			processErr := p.Process(t.Context())
			another := signedFixture(t, 3, 3)
			id, submitErr := p.Submit(t.Context(), "another", another.Signed, another.Reference, another.Funding)
			rows := p.Doctor(n.tip)
			if !errors.Is(processErr, ErrDurability) || len(n.posts) != 0 || id != "" || !errors.Is(submitErr, ErrNotWritten) ||
				len(rows) != 1 || rows[0].Code != "journal_blocked" {
				t.Fatalf("damaged journal: process=%v posts=%d submit=%q/%v doctor=%+v", processErr, len(n.posts), id, submitErr, rows)
			}
		})
	}
}

func TestNodePostDurabilityBoundaries(t *testing.T) {
	for _, stage := range []string{"file-sync", "directory-sync"} {
		t.Run(stage, func(t *testing.T) {
			n, dir := newPostTest(), t.TempDir()
			p := Open(dir, 0, n.deps())
			c := signedFixture(t, 1, 1)
			var fileSynced, dirSynced bool
			path := filepath.Join(dir, journalName)
			p.sync.file = func(f *os.File) error {
				if f.Name() != dir {
					fileSynced = true
					if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("journal visible before file sync: %v", err)
					}
					if stage == "file-sync" {
						return fs.ErrPermission
					}
					return f.Sync()
				}
				dirSynced = true
				if !fileSynced {
					t.Fatal("directory synced before file")
				}
				j, err := readJournal(path)
				if err != nil || len(j.Entries) != 1 {
					t.Fatalf("journal unavailable at directory sync: %v", err)
				}
				return fs.ErrPermission
			}
			id, err := p.Submit(t.Context(), "tm_fixture", c.Signed, c.Reference, c.Funding)
			uncertain := stage == "directory-sync"
			want := ErrNotWritten
			if uncertain {
				want = ErrDurability
			}
			if id != "" || err != want || !fileSynced || dirSynced != uncertain || len(n.posts) != 0 {
				t.Fatalf("submission %q %v, file sync=%t directory sync=%t", id, err, fileSynced, dirSynced)
			}
			_, statErr := os.Stat(filepath.Join(dir, journalName))
			if uncertain != (statErr == nil) {
				t.Fatalf("unexpected rename outcome: %v", statErr)
			}
		})
	}
}

type submitBarrier struct {
	*postTest
	entered chan<- struct{}
	release <-chan struct{}
}

func (w submitBarrier) SnapshotChange(ctx context.Context, c Candidate) ([]Change, error) {
	w.entered <- struct{}{}
	select {
	case <-w.release:
		return w.postTest.SnapshotChange(ctx, c)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestNodePostConcurrentOpens(t *testing.T) {
	dir := t.TempDir()
	c := signedFixture(t, 1, 1)
	entered, release := make(chan struct{}, 2), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, results := make(chan struct{}, 2), make(chan error, 2)
	submit := func() {
		n := newPostTest()
		deps := n.deps()
		deps.Wallet = submitBarrier{n, entered, release}
		p := Open(dir, 0, deps)
		started <- struct{}{}
		_, err := p.Submit(ctx, "tm_fixture", c.Signed, c.Reference, c.Funding)
		results <- err
	}
	go submit()
	<-entered
	go submit()
	<-started
	<-started
	select {
	case <-entered:
		close(release)
		t.Fatal("second poster entered submission before the first committed")
	case <-time.After(100 * time.Millisecond):
		close(release)
	}
	a, b := <-results, <-results
	if !((a == nil && b == ErrPending) || (a == ErrPending && b == nil)) {
		t.Fatalf("submissions: %v, %v", a, b)
	}
}

func TestNodePostJournalRejectsAtomicSuffix(t *testing.T) {
	dir := t.TempDir()
	c := signedFixture(t, 1, 1)
	c.Signed = append(c.Signed, 0x42)
	j := journal{Version: 1, Entries: []record{{Key: "fixture", Started: 10, Original: c}}}
	if err := saveJournal(filepath.Join(dir, journalName), j); err != nil {
		t.Fatal(err)
	}
	if _, err := readJournal(filepath.Join(dir, journalName)); err == nil {
		t.Fatal("loaded Atomic BEEF with trailing data")
	}
}

type largeChangeWallet struct {
	*postTest
	size int
}

func (w largeChangeWallet) SnapshotChange(context.Context, Candidate) ([]Change, error) {
	return []Change{{Index: 0, Prefix: "p", Suffix: "s", Instructions: strings.Repeat("a", w.size)}}, nil
}

func TestNodePostFullJournalAlarm(t *testing.T) {
	dir, n, c := t.TempDir(), newPostTest(), signedFixture(t, 1, 1)
	change, _ := (largeChangeWallet{}).SnapshotChange(t.Context(), c)
	c.Change = change
	j := journal{Version: 1, Entries: []record{{Key: "fixture", Started: n.tip, Original: c}}}
	base, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	size := ByteCap - len(base)
	t.Run("reserve-alarm-space", func(t *testing.T) {
		deps := n.deps()
		deps.Wallet = largeChangeWallet{n, size}
		p := Open(t.TempDir(), 0, deps)
		if id, err := p.Submit(t.Context(), "fixture", c.Signed, c.Reference, c.Funding); id != "" || err == nil {
			t.Fatalf("admitted entry without alarm space: %q %v", id, err)
		}
		deps.Wallet = largeChangeWallet{n, size - len(`,"readback_failed":true`)}
		p = Open(t.TempDir(), 0, deps)
		if _, err := p.Submit(t.Context(), "fixture", c.Signed, c.Reference, c.Funding); err != nil {
			t.Fatal(err)
		}
		n.mergeErr = errors.New("wallet read-back failed")
		setProof(t, n, c, n.tip, true)
		processFixture(t, p)
		if len(p.Doctor(n.tip)) != 1 {
			t.Fatal("journal had no space to record the alarm")
		}
	})

	t.Run("already-full", func(t *testing.T) {
		// A journal from the previous format may already occupy all of its space.
		p := Open(dir, 0, n.deps())
		c.Change[0].Instructions = strings.Repeat("a", size)
		j.Entries[0].Original = c
		if err := saveJournal(filepath.Join(dir, journalName), j); err != nil {
			t.Fatal(err)
		}
		n.mergeErr = errors.New("wallet read-back failed")
		setProof(t, n, c, n.tip, true)
		if err := p.Process(t.Context()); err == nil {
			t.Fatal("expected alarm persistence to exceed the cap")
		}
		rows := p.Doctor(n.tip)
		if len(rows) != 1 || rows[0].Code != "wallet_readback_failed" {
			t.Fatalf("in-memory alarm was lost: %+v", rows)
		}
	})
}

type oneBrokenReadbackWallet struct {
	*postTest
	txid string
}

func (w oneBrokenReadbackWallet) MergeMined(ctx context.Context, c Candidate, beef []byte, pin ProofPin) error {
	if c.TxID == w.txid {
		return errors.New("wallet read-back failed")
	}
	return w.postTest.MergeMined(ctx, c, beef, pin)
}

func TestNodePostFullJournalDoesNotBlockOtherEntries(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	ctx := t.Context()
	first, second := signedFixture(t, 1, 1), signedFixture(t, 2, 2)
	first.Change, _ = n.SnapshotChange(ctx, first)
	second.Change, _ = n.SnapshotChange(ctx, second)
	j := journal{Version: 1, Entries: []record{
		{Key: "first", Started: 10, Original: first},
		{Key: "second", Started: 10, Original: second},
	}}
	encoded, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	j.Entries[0].Original.Change[0].Instructions = strings.Repeat("a", ByteCap-len(encoded))
	path := filepath.Join(dir, journalName)
	if err := saveJournal(path, j); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != ByteCap {
		t.Fatalf("journal is not at the byte cap: %v, %v", info, err)
	}

	deps := n.deps()
	deps.Wallet = oneBrokenReadbackWallet{n, first.TxID}
	p := Open(dir, 0, deps)
	setProof(t, n, first, 10, true)
	for _, height := range []uint32{10, 11} {
		n.tip = height
		err := p.Process(ctx)
		rows := p.Doctor(height)
		if len(rows) != 1 || rows[0].Code != "wallet_readback_failed" || rows[0].Fields["txid"] != first.TxID {
			t.Fatalf("height %d lost the in-memory alarm: %+v", height, rows)
		}
		if len(n.posts) != int(height-9) || !bytes.Equal(n.posts[len(n.posts)-1], second.Signed) || !errors.Is(err, ErrNotWritten) {
			t.Fatalf("height %d: posts=%d, want a post of the second entry while the alarm is unsaved, err=%v", height, len(n.posts), err)
		}
	}
	setProof(t, n, second, 11, true)
	if err := p.Process(ctx); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("expected the alarm write to meet the cap before retirement: %v", err)
	}
	if !slices.Equal(n.merged, []string{second.TxID}) || p.Pending("second") || !p.Pending("first") {
		t.Fatal("second entry did not retire independently of the broken first entry")
	}
	rows := p.Doctor(11)
	if len(rows) != 1 || rows[0].Code != "wallet_readback_failed" {
		t.Fatalf("retirement lost the in-memory alarm: %+v", rows)
	}
	delete(n.proofs, first.TxID)
	processFixture(t, p)
	if rows := Open(dir, 0, deps).Doctor(11); len(rows) != 1 || rows[0].Code != "wallet_readback_failed" {
		t.Fatalf("freed space did not make the alarm durable while proof was unavailable: %+v", rows)
	}
}

type movingProofHeaders struct{ *postTest }

func (h movingProofHeaders) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	valid, err := h.postTest.IsValidRootForHeight(ctx, root, height)
	delete(h.roots, height)
	return valid, err
}

func TestNodePostRechecksProofBeforeMerge(t *testing.T) {
	n := newPostTest()
	deps := n.deps()
	deps.Headers = movingProofHeaders{n}
	p := Open(t.TempDir(), 0, deps)
	c := signedFixture(t, 1, 1)
	submitFixture(t, p, c)
	setProof(t, n, c, n.tip, true)
	processFixture(t, p)
	if len(n.merged) != 0 || !p.Pending("tm_fixture") {
		t.Fatal("wallet merge ran with a displaced proof")
	}
}

func TestNodePostResumeBothSaved(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	a, b := signedFixture(t, 1, 1), signedFixture(t, 2, 1)
	submitFixture(t, p, a)
	b.Change, _ = n.SnapshotChange(t.Context(), b)
	n.tip += DefaultAlarmBlocks
	lock, err := LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	markerPath := filepath.Join(dir, recoveryMarker)
	p.sync.file = func(f *os.File) error {
		if err := f.Sync(); err != nil || f.Name() != dir {
			return err
		}
		marker, err := readRecovery(markerPath)
		if err == nil && marker.Stage == recoverySaved {
			return fs.ErrPermission
		}
		return nil
	}
	_, err = p.ReplaceOffline(t.Context(), lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
			if err := checkpoint(nil); err != nil {
				return Candidate{}, err
			}
			return b, checkpoint(&b)
		}, nil
	})
	if err == nil || !RecoveryInterrupted(dir) {
		t.Fatalf("expected interrupted marker removal: %v", err)
	}
	p = Open(dir, 0, n.deps())
	id, err := p.ReplaceOffline(t.Context(), lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		t.Fatal("a fully saved pair re-entered the wallet")
		return nil, nil
	})
	if err != nil || id != b.TxID || RecoveryInterrupted(dir) {
		t.Fatalf("saved pair did not finish: %q %v", id, err)
	}
	processFixture(t, p)
	if len(n.posts) != 2 || string(n.posts[0]) != string(a.Signed) || string(n.posts[1]) != string(b.Signed) {
		t.Fatal("restart did not post the saved pair")
	}
}
