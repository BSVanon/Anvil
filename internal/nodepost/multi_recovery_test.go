package nodepost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func multiSignedFixture(t *testing.T, output byte, parents ...byte) Candidate {
	t.Helper()
	c := signedFixture(t, output, parents[0])
	tx, err := atomicSubject(c.Signed)
	if err != nil {
		t.Fatal(err)
	}
	tx.Inputs[0].SourceTransaction.MerklePath.BlockHeight = uint32(parents[0])
	for _, parent := range parents[1:] {
		source := signedFixture(t, output, parent)
		other, err := atomicSubject(source.Signed)
		if err != nil {
			t.Fatal(err)
		}
		other.Inputs[0].SourceTransaction.MerklePath.BlockHeight = uint32(parent)
		tx.Inputs = append(tx.Inputs, other.Inputs[0])
		c.Funding = append(c.Funding, source.Funding[0])
	}
	c.Signed, err = tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	c.TxID = tx.TxID().String()
	c.Change, _ = (*postTest)(nil).SnapshotChange(t.Context(), c)
	return c
}

type multiSpendCheck struct {
	*postTest
	checked []string
}

func (n *multiSpendCheck) CheckUnspentEverywhere(ctx context.Context, coin, retry string) bool {
	n.checked = append(n.checked, coin)
	return n.postTest.CheckUnspentEverywhere(ctx, coin, retry)
}

func TestOfflineReplacementChecksThirdInput(t *testing.T) {
	c := multiSignedFixture(t, 1, 2, 3, 4)
	n := &multiSpendCheck{postTest: newPostTest()}
	n.coin, n.competitor = c.Funding[2], "spent"
	deps := n.deps()
	deps.Spends = n
	dir := t.TempDir()
	p := Open(dir, 2, deps)
	submitFixture(t, p, c)
	n.tip += 2
	lock, err := LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	path := filepath.Join(dir, journalName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := p.ReplaceOffline(t.Context(), lock, "tm_fixture", func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
		t.Fatal("wallet recovery was called with a spent third input")
		return nil, nil
	})
	if id != "" || !errors.Is(err, ErrReplacement) || !slices.Equal(n.checked, c.Funding) {
		t.Fatalf("refusal: id=%q err=%v checked=%v", id, err, n.checked)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) || RecoveryInterrupted(dir) {
		t.Fatalf("eligibility refusal changed durable state: %v", err)
	}
}

func TestJournalMultiInputReplacementSet(t *testing.T) {
	original := multiSignedFixture(t, 1, 2, 3, 4)
	for _, tc := range []struct {
		name    string
		parents []byte
		valid   bool
	}{
		{name: "missing", parents: []byte{2, 3}},
		{name: "extra", parents: []byte{2, 3, 4, 5}},
		{name: "different", parents: []byte{2, 3, 5}},
		{name: "equal-reordered", parents: []byte{4, 2, 3}, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			replacement := multiSignedFixture(t, 2, tc.parents...)
			p := Open(dir, 2, newPostTest().deps())
			writeMultiPair(t, dir, original, replacement)
			status, pending, err := p.Status("tm_fixture")
			rows := p.Doctor(10)
			if tc.valid {
				if err != nil || !pending || status.Replacement != replacement.TxID {
					t.Fatalf("valid journal did not load: %+v %t %v", status, pending, err)
				}
			} else if !errors.Is(err, ErrDurability) || !p.Pending("tm_fixture") || len(rows) != 1 || rows[0].Code != "journal_blocked" {
				t.Fatalf("invalid journal not blocked: %+v %t %v; doctor=%+v", status, pending, err, rows)
			}
		})
	}
}

func writeMultiPair(t *testing.T, dir string, original, replacement Candidate) {
	t.Helper()
	entry := postingRecord("tm_fixture", 1, original)
	entry.Replacement = &replacement
	// Bypass save-time admission so validation runs only at load.
	data, err := journal{Version: journalVersion, Entries: []record{entry}}.encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, journalName), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestMultiInputPairSettlesAtSix(t *testing.T) {
	original, replacement := multiSignedFixture(t, 1, 2, 3, 4), multiSignedFixture(t, 2, 4, 3, 2)
	for _, mode := range []string{"original-wins", "replacement-wins"} {
		t.Run(mode, func(t *testing.T) {
			winner, loser := original, replacement
			if mode == "replacement-wins" {
				winner, loser = loser, winner
			}
			dir := t.TempDir()
			n := newPostTest()
			p := Open(dir, 2, n.deps())
			writeMultiPair(t, dir, original, replacement)
			setProof(t, n, winner, n.tip, true)
			for depth := 1; depth < 6; depth++ {
				processFixture(t, p)
				if !p.Pending("tm_fixture") || len(n.merged) != 0 || len(n.retired) != 0 {
					t.Fatalf("pair settled at depth %d", depth)
				}
				n.tip++
			}
			processFixture(t, p)
			if p.Pending("tm_fixture") || !slices.Equal(n.merged, []string{winner.TxID}) ||
				!slices.Equal(n.retired, []string{loser.TxID + ":" + winner.TxID}) {
				t.Fatalf("pair did not settle at depth six: merged=%v retired=%v", n.merged, n.retired)
			}
		})
	}
}

func TestMultiInputOfflineJournalCheckpoints(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write int
		stage recoveryStage
	}{
		{name: "journal-renamed", write: 4, stage: recoverySigned},
		{name: "both-saved", write: 5, stage: recoverySaved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n := newPostTest()
			p := Open(dir, 2, n.deps())
			original := multiSignedFixture(t, 1, 2, 3, 4)
			replacement := multiSignedFixture(t, 2, 4, 3, 2)
			submitFixture(t, p, original)
			n.tip += 2
			lock, err := LockDataDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			directorySyncs := 0
			p.sync.file = func(f *os.File) error {
				info, err := f.Stat()
				if err != nil {
					return err
				}
				if info.IsDir() {
					directorySyncs++
					if directorySyncs == tc.write {
						return errors.New("fixture interrupted directory sync")
					}
				}
				return f.Sync()
			}
			prepare := func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error) {
				return func(_ context.Context, checkpoint func(*Candidate) error) (Candidate, error) {
					if err := checkpoint(nil); err != nil {
						return Candidate{}, err
					}
					return replacement, checkpoint(&replacement)
				}, nil
			}
			id, err := p.ReplaceOffline(t.Context(), lock, "tm_fixture", prepare)
			if id != "" || !errors.Is(err, ErrOffline) || directorySyncs != tc.write {
				t.Fatalf("interruption: txid=%q error=%v writes=%d", id, err, directorySyncs)
			}
			marker, err := readRecovery(filepath.Join(dir, recoveryMarker))
			if err != nil || marker.Stage != tc.stage || marker.Replacement == nil || marker.Replacement.TxID != replacement.TxID {
				t.Fatalf("wrong durable stage: %+v %v", marker, err)
			}
			p = Open(dir, 2, n.deps())
			id, err = p.ReplaceOffline(t.Context(), lock, "tm_fixture", nil)
			if err != nil || id != replacement.TxID || RecoveryInterrupted(dir) {
				t.Fatalf("resume: txid=%q error=%v", id, err)
			}
			status, pending, err := p.Status("tm_fixture")
			if err != nil || !pending || status.Replacement != replacement.TxID {
				t.Fatalf("pair missing after resumption: %+v %t %v", status, pending, err)
			}
		})
	}
}
