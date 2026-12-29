package headers

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// Synthetic chains for the sync paths from genesis. Mainnet difficulty cannot
// be mined in a test, so these tests mine at bits 0x2000ffff (about 256 tries
// a header) and give the store testRules: the regtest proof-of-work limit, a
// checkpoint on the synthetic chain, and the difficulty algorithm from height
// 0. Each synthetic header has real proof of work for its bits, and the
// stores are production stores (NewStore) unless a test says otherwise.

const (
	synthLen      = 400
	synthCPHeight = 150
	synthBits     = 0x2000ffff // work 256; at 600-second spacing the algorithm gives exactly these bits
)

var (
	synthOnce  sync.Once
	synthChain []*wire.BlockHeader // heights 1..synthLen on the mainnet genesis block
)

// synthSetup returns the mined synthetic chain and test rules whose
// checkpoint is its block at synthCPHeight.
func synthSetup(t *testing.T) ([]*wire.BlockHeader, *chainRules) {
	t.Helper()
	synthOnce.Do(func() {
		synthChain = mineChain(t, genesisHash(t), synthLen, synthBits, 1231006505+600, 600, 0x5a)
	})
	cp := checkpoint{height: synthCPHeight, hash: synthChain[synthCPHeight-1].BlockHash()}
	return synthChain, testRules(cp)
}

func genesisHash(t testing.TB) chainhash.Hash {
	t.Helper()
	var g wire.BlockHeader
	if err := g.Deserialize(bytes.NewReader(genesisHeaderBytes)); err != nil {
		t.Fatal(err)
	}
	return g.BlockHash()
}

// ruledStore opens a fresh store and gives it rules r (the test-only hook).
func ruledStore(t *testing.T, kind storeKind, r *chainRules) *Store {
	t.Helper()
	open := NewStore
	if kind == hashSkipStore {
		open = NewTestStore
	}
	s, err := open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.rules = r
	return s
}

// TestSyntheticFirstSyncFromGenesis: a store syncing from genesis takes a
// mined chain up to, through and past the checkpoint, where the floor and
// the difficulty check apply, by P2P sync and by HTTP fallback sync.
func TestSyntheticFirstSyncFromGenesis(t *testing.T) {
	chain, r := synthSetup(t)
	wantChecked := uint64(synthLen - synthCPHeight)

	t.Run("P2P", func(t *testing.T) {
		s := ruledStore(t, productionStore, r)
		tip, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{chain}})
		if err != nil || tip != synthLen {
			t.Fatalf("tip %d err %v, want %d", tip, err, synthLen)
		}
		if st := s.DifficultyCheck(); st.Checked != wantChecked || st.Mismatches != 0 {
			t.Fatalf("difficulty check %+v, want %d checked and no mismatch", st, wantChecked)
		}
	})

	t.Run("HTTP fallback", func(t *testing.T) {
		s := ruledStore(t, productionStore, r)
		srv := serveChain(t, chainToRaw(t, genesisHeaderBytes, chain))
		tip, err := NewSyncer(s, wire.MainNet, testLogger()).SyncFromHTTPPeer(srv.URL)
		if err != nil || tip != synthLen {
			t.Fatalf("tip %d err %v, want %d", tip, err, synthLen)
		}
		if st := s.DifficultyCheck(); st.Checked != wantChecked || st.Mismatches != 0 {
			t.Fatalf("difficulty check %+v, want %d checked and no mismatch", st, wantChecked)
		}
	})
}

// TestMainnetRulesFirstSyncFromGenesis: under the production rules a store
// syncing from genesis applies only the proof-of-work check below the
// checkpoint, so a long synthetic chain at the proof-of-work limit is taken
// (by a store that skips the hash comparison: such headers cannot be mined in
// a test) and the floor and difficulty check never run.
func TestMainnetRulesFirstSyncFromGenesis(t *testing.T) {
	s := tmpStore(t)
	genesis, _ := s.HashAtHeight(0)
	chain, _ := buildChain(genesis, 3000, saltA, 0)
	tip, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{chain[:2000], chain[2000:]}})
	if err != nil || tip != 3000 {
		t.Fatalf("tip %d err %v, want 3000", tip, err)
	}
	if st := s.DifficultyCheck(); st.Checked != 0 {
		t.Fatalf("difficulty check ran below the checkpoint: %+v", st)
	}
}

// TestSyntheticSyncRejectsForgedHeaders: P2P and HTTP fallback sync reject a
// header far below the difficulty floor, and P2P sync's reorg path rejects a
// fork that branches below the checkpoint, whether it reaches the checkpoint
// height or ends below it with more work.
func TestSyntheticSyncRejectsForgedHeaders(t *testing.T) {
	chain, r := synthSetup(t)
	last := chain[synthLen-1]
	easy := mineChain(t, last.BlockHash(), 1, 0x207fffff, last.Timestamp.Unix()+600, 600, 0x66) // work 2, not 256

	t.Run("P2P, easy header", func(t *testing.T) {
		s := ruledStore(t, productionStore, r)
		if err := s.AddHeaders(1, chain); err != nil {
			t.Fatal(err)
		}
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{easy}})
		wantFloorRejection(t, err)
		if s.Tip() != synthLen {
			t.Fatalf("tip %d", s.Tip())
		}
	})

	t.Run("HTTP fallback, easy header", func(t *testing.T) {
		s := ruledStore(t, productionStore, r)
		if err := s.AddHeaders(1, chain); err != nil {
			t.Fatal(err)
		}
		srv := serveChain(t, chainToRaw(t, genesisHeaderBytes, append(append([]*wire.BlockHeader{}, chain...), easy...)))
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncFromHTTPPeer(srv.URL)
		wantFloorRejection(t, err)
		if s.Tip() != synthLen {
			t.Fatalf("tip %d", s.Tip())
		}
	})

	t.Run("P2P reorg path, fork through the checkpoint height", func(t *testing.T) {
		s := ruledStore(t, productionStore, r)
		if err := s.AddHeaders(1, chain[:200]); err != nil {
			t.Fatal(err)
		}
		fork := mineChain(t, chain[99].BlockHash(), 120, synthBits, chain[100].Timestamp.Unix(), 600, 0x77) // heights 101-220
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{fork}})
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("err = %v, want ErrCheckpointMismatch", err)
		}
		assertSynthTip(t, s, chain, 200)
	})

	t.Run("P2P reorg path, heavier fork ending below the checkpoint", func(t *testing.T) {
		s := ruledStore(t, hashSkipStore, r)
		if err := s.AddHeaders(1, chain[:200]); err != nil {
			t.Fatal(err)
		}
		fork := withBits(chain[99].BlockHash(), 20, 0x03000001, chain[100]) // heights 101-120, work 2^255 each
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{fork}})
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("err = %v, want ErrCheckpointMismatch", err)
		}
		assertSynthTip(t, s, chain, 200)
	})
}

func assertSynthTip(t *testing.T, s *Store, chain []*wire.BlockHeader, tip uint32) {
	t.Helper()
	if s.Tip() != tip {
		t.Fatalf("tip %d, want %d", s.Tip(), tip)
	}
	for _, h := range []uint32{synthCPHeight, tip} {
		got, err := s.HashAtHeight(h)
		if err != nil || *got != chain[h-1].BlockHash() {
			t.Fatalf("block at %d is %v (err %v), want the synthetic chain's", h, got, err)
		}
	}
}

// TestObserveCounterRisesAndNeverRejects: headers whose bits differ from the
// difficulty algorithm's (0x2000fffe where it gives 0x2000ffff; both have
// work 256, so the algorithm's result does not move) are stored, counted in
// /status's DifficultyCheck, and logged at most once a minute, a batch at
// most once; the log line runs after the store lock is released.
func TestObserveCounterRisesAndNeverRejects(t *testing.T) {
	chain, r := synthSetup(t)
	s := ruledStore(t, productionStore, r)
	if err := s.AddHeaders(1, chain); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	var logs [][]any
	s.diff.now = func() time.Time { return clock }
	s.diff.warn = func(_ string, args ...any) {
		_ = s.Tip() // would block forever if the store lock were held here
		logs = append(logs, args)
	}
	base := s.DifficultyCheck().Checked

	prev := chain[synthLen-1]
	add := func(h uint32, n int) {
		t.Helper()
		hdrs := mineChain(t, prev.BlockHash(), n, 0x2000fffe, prev.Timestamp.Unix()+600, 600, byte(h))
		done := make(chan error, 1)
		go func() { done <- s.AddHeaders(h, hdrs) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("height %d: %v", h, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("AddHeaders did not return: logging under the store lock?")
		}
		prev = hdrs[n-1]
	}

	add(synthLen+1, 1)
	st := s.DifficultyCheck()
	if s.Tip() != synthLen+1 || st.Checked != base+1 || st.Mismatches != 1 || len(logs) != 1 {
		t.Fatalf("tip %d, stats %+v, %d log lines; want the header kept, counted and logged", s.Tip(), st, len(logs))
	}
	want := DifficultyMismatch{Height: synthLen + 1, Hash: prev.BlockHash().String(),
		ExpectedBits: "0x2000ffff", ActualBits: "0x2000fffe", At: "2026-11-26T12:00:00Z"}
	if st.LastMismatch == nil || *st.LastMismatch != want {
		t.Fatalf("last mismatch %+v, want %+v", st.LastMismatch, want)
	}
	if got := logArg(logs[0], "hash"); got != nil {
		t.Fatalf("difficulty warning included a block hash: %v", got)
	}

	clock = clock.Add(30 * time.Second)
	add(synthLen+2, 1)
	if st := s.DifficultyCheck(); st.Mismatches != 2 || len(logs) != 1 {
		t.Fatalf("stats %+v, %d log lines; want a second mismatch counted, not logged", st, len(logs))
	}

	clock = clock.Add(31 * time.Second)
	add(synthLen+3, 1)
	if st := s.DifficultyCheck(); st.Mismatches != 3 || s.Tip() != synthLen+3 || len(logs) != 2 {
		t.Fatalf("tip %d, stats %+v, %d log lines; want a third mismatch counted and logged", s.Tip(), st, len(logs))
	}
	if got := logArg(logs[1], "not_logged_since_last"); got != uint64(1) {
		t.Fatalf("second log line reports %v held-back mismatches, want 1", got)
	}
	if got := logArg(logs[1], "height"); got != uint32(synthLen+3) {
		t.Fatalf("second log line is for height %v", got)
	}

	// A batch of three mismatches a minute later: one line, for the first.
	clock = clock.Add(61 * time.Second)
	add(synthLen+4, 3)
	st = s.DifficultyCheck()
	if st.Checked != base+6 || st.Mismatches != 6 || st.LastMismatch.Height != synthLen+6 || len(logs) != 3 {
		t.Fatalf("stats %+v, %d log lines; want three more counted and one line", st, len(logs))
	}
	if got := logArg(logs[2], "height"); got != uint32(synthLen+4) {
		t.Fatalf("the batch's log line is for height %v, want its first mismatch", got)
	}
	clock = clock.Add(61 * time.Second)
	add(synthLen+7, 1)
	if got := logArg(logs[3], "not_logged_since_last"); len(logs) != 4 || got != uint64(2) {
		t.Fatalf("%d log lines, the last reporting %v held-back mismatches; want 4 and 2", len(logs), got)
	}
}

func logArg(args []any, key string) any {
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == key {
			return args[i+1]
		}
	}
	return nil
}
