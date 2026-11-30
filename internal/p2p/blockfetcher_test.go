package p2p

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

func TestBlockTxFetcherBudgetEvictsOldestBlock(t *testing.T) {
	tx1, tx2, tx3 := blockTestTx(1), blockTestTx(2), blockTestTx(3)
	budget := 2 * cachedTxBytes(tx1)
	f := NewBlockTxFetcher(nil, nil)
	f.SetCacheMaxBytes(budget)
	blocks := [][]*wire.MsgTx{{tx1}, {tx2}, {tx3}}
	var mu sync.Mutex
	f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) {
		mu.Lock()
		defer mu.Unlock()
		block := blocks[0]
		blocks = blocks[1:]
		return block, nil
	}
	for i, tx := range []*wire.MsgTx{tx1, tx2, tx3} {
		if _, err := f.FetchTxFromBlock(displayTxid(tx), testBlockHash(i+1)); err != nil {
			t.Fatalf("fetch block %d: %v", i+1, err)
		}
	}
	if f.cacheBytes > budget {
		t.Fatalf("cache bytes = %d, want <= %d", f.cacheBytes, budget)
	}
	if _, ok := f.LookupCachedTx(displayTxid(tx1)); ok {
		t.Fatal("oldest block transaction remained cached")
	}
	if _, ok := f.LookupCachedTx(displayTxid(tx2)); !ok {
		t.Fatal("second block transaction was evicted before the oldest")
	}
}

func TestBlockTxFetcherOverHalfAndZeroBudgetDoNotCache(t *testing.T) {
	tx := blockTestTx(1)
	want, err := serializeTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, budget := range []int64{2*cachedTxBytes(tx) - 1, 0} {
		t.Run(fmt.Sprintf("budget-%d", budget), func(t *testing.T) {
			f := NewBlockTxFetcher(nil, nil)
			f.SetCacheMaxBytes(budget)
			f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) { return []*wire.MsgTx{tx}, nil }
			got, err := f.FetchTxFromBlock(displayTxid(tx), testBlockHash(1))
			if err != nil {
				t.Fatal(err)
			}
			if got != hex.EncodeToString(want) {
				t.Fatal("returned transaction differs from downloaded transaction")
			}
			if f.BlockCached(testBlockHash(1)) {
				t.Fatal("uncacheable block was retained")
			}
		})
	}
}

func TestBlockTxFetcherCachesBootstrapBlockWithoutRequestedTransaction(t *testing.T) {
	tx := blockTestTx(1)
	for _, budget := range []int64{4 * cachedTxBytes(tx), 0} {
		t.Run(fmt.Sprintf("budget-%d", budget), func(t *testing.T) {
			f := NewBlockTxFetcher(nil, nil)
			f.SetCacheMaxBytes(budget)
			f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) { return []*wire.MsgTx{tx}, nil }
			blockHash := testBlockHash(1)
			_, err := f.FetchTxFromBlock(strings.Repeat("0", 64), blockHash)
			if err == nil {
				t.Fatal("bootstrap fetch unexpectedly found its dummy transaction")
			}
			if budget == 0 {
				if f.BlockCached(blockHash) {
					t.Fatal("zero-budget bootstrap block was cached")
				}
				return
			}
			if !f.BlockCached(blockHash) {
				t.Fatal("bootstrap block was not cached")
			}
			if _, ok := f.LookupCachedTx(displayTxid(tx)); !ok {
				t.Fatal("transaction from bootstrap block was not cached")
			}
		})
	}
}

func TestBlockTxFetcherLookupDoesNotWaitForDownload(t *testing.T) {
	cached, downloading := blockTestTx(1), blockTestTx(2)
	f := NewBlockTxFetcher(nil, nil)
	f.SetCacheMaxBytes(8 * cachedTxBytes(cached))
	f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) { return []*wire.MsgTx{cached}, nil }
	if _, err := f.FetchTxFromBlock(displayTxid(cached), testBlockHash(1)); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) {
		close(started)
		<-release
		return []*wire.MsgTx{downloading}, nil
	}
	go func() { _, _ = f.FetchTxFromBlock(displayTxid(downloading), testBlockHash(2)) }()
	<-started
	done := make(chan bool, 1)
	go func() { _, ok := f.LookupCachedTx(displayTxid(cached)); done <- ok }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("cached transaction was not found")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("cache lookup waited for a download")
	}
	close(release)
}

func TestBlockTxFetcherSingleFlightPerBlock(t *testing.T) {
	tx := blockTestTx(1)
	f := NewBlockTxFetcher(nil, nil)
	f.SetCacheMaxBytes(4 * cachedTxBytes(tx))
	started, secondStarted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var startOnce sync.Once
	calls := 0
	f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		startOnce.Do(func() { close(started) })
		<-release
		return []*wire.MsgTx{tx}, nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := f.FetchTxFromBlock(displayTxid(tx), testBlockHash(1)); err != nil {
			t.Errorf("first fetch: %v", err)
		}
	}()
	<-started
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(secondStarted)
		if _, err := f.FetchTxFromBlock(displayTxid(tx), testBlockHash(1)); err != nil {
			t.Errorf("second fetch: %v", err)
		}
	}()
	<-secondStarted
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("download calls = %d, want 1", calls)
	}
}

func TestVerifyBlockGenesisVector(t *testing.T) {
	block := genesisBlock(t)
	const wantHash = "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"
	const wantTxid = "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b"
	if got := block.Header.BlockHash().String(); got != wantHash {
		t.Fatalf("genesis block hash = %s, want published value %s", got, wantHash)
	}
	want, err := chainhash.NewHashFromStr(wantHash)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyBlock(want, block); err != nil {
		t.Fatalf("verify genesis block: %v", err)
	}
	if got := displayTxid(block.Transactions[0]); got != wantTxid {
		t.Fatalf("coinbase display txid = %s, want published value %s", got, wantTxid)
	}
}

func TestVerifyBlockRefusals(t *testing.T) {
	const wantHash = "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"
	want, err := chainhash.NewHashFromStr(wantHash)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("different wanted hash", func(t *testing.T) {
		wrong := *want
		wrong[0] ^= 1
		if err := verifyBlock(&wrong, genesisBlock(t)); err == nil {
			t.Fatal("accepted block for a different requested hash")
		}
	})
	t.Run("no transactions", func(t *testing.T) {
		block := genesisBlock(t)
		block.Transactions = nil
		if err := verifyBlock(want, block); err == nil {
			t.Fatal("accepted block without transactions")
		}
	})
	t.Run("merkle mismatch", func(t *testing.T) {
		block := genesisBlock(t)
		block.Transactions[0].TxIn[0].SignatureScript[0] ^= 1
		if err := verifyBlock(want, block); err == nil {
			t.Fatal("accepted block with transactions that do not match its merkle root")
		}
	})
}

func TestFetchBlockRefusesWrongBlockAndAcceptsRightBlock(t *testing.T) {
	block := genesisBlock(t)
	want := block.Header.BlockHash()
	wrong := want
	wrong[0] ^= 1
	t.Run("wrong", func(t *testing.T) {
		f, peer, done := pipeBlockPeer(t, block)
		defer peer.conn.Close()
		if _, err := f.fetchBlock(peer, &wrong); err == nil {
			t.Fatal("accepted a block for a different requested hash")
		}
		if err := <-done; err != nil {
			t.Fatalf("pipe peer: %v", err)
		}
	})
	t.Run("right", func(t *testing.T) {
		f, peer, done := pipeBlockPeer(t, block)
		defer peer.conn.Close()
		txs, err := f.fetchBlock(peer, &want)
		if err != nil {
			t.Fatalf("fetch right block: %v", err)
		}
		if len(txs) != 1 || displayTxid(txs[0]) != displayTxid(block.Transactions[0]) {
			t.Fatal("right block transactions were not returned")
		}
		if err := <-done; err != nil {
			t.Fatalf("pipe peer: %v", err)
		}
	})
}

func TestBlockTxFetcherEmptyBlocksAreNeverCached(t *testing.T) {
	f := NewBlockTxFetcher(nil, nil)
	// A budget far above twice the fixed block charge, so only the explicit
	// empty-block refusal keeps these blocks out of the cache.
	f.SetCacheMaxBytes(1 << 20)
	f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) { return nil, nil }
	for i := 1; i <= 1000; i++ {
		if _, err := f.FetchTxFromBlock(strings.Repeat("0", 64), testBlockHash(i)); err == nil {
			t.Fatalf("empty block %d unexpectedly satisfied requested transaction", i)
		}
	}
	if len(f.blockCache) != 0 || f.cacheOrder.Len() != 0 {
		t.Fatalf("empty blocks cached: map=%d order=%d", len(f.blockCache), f.cacheOrder.Len())
	}
}

func TestBlockTxFetcherCountsBlockOverhead(t *testing.T) {
	tx := blockTestTx(1)
	raw, err := serializeTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	f := NewBlockTxFetcher(nil, nil)
	f.SetCacheMaxBytes(1 << 20)
	f.fetchBlockFn = func(*chainhash.Hash) ([]*wire.MsgTx, error) { return []*wire.MsgTx{tx}, nil }
	if _, err := f.FetchTxFromBlock(displayTxid(tx), testBlockHash(1)); err != nil {
		t.Fatal(err)
	}
	want := int64(len(raw)+len(displayTxid(tx))) + blockCacheEntryOverhead + blockCacheBlockOverhead
	if f.cacheBytes != want {
		t.Fatalf("cache bytes = %d, want %d", f.cacheBytes, want)
	}
}

func TestBlockTxFetcherParallelCacheStaysWithinBudget(t *testing.T) {
	txs := []*wire.MsgTx{blockTestTx(1), blockTestTx(2), blockTestTx(3), blockTestTx(4)}
	budget := 2 * cachedTxBytes(txs[0])
	f := NewBlockTxFetcher(nil, nil)
	f.SetCacheMaxBytes(budget)
	f.fetchBlockFn = func(hash *chainhash.Hash) ([]*wire.MsgTx, error) {
		return []*wire.MsgTx{txs[int(hash[0])%len(txs)]}, nil
	}
	var wg sync.WaitGroup
	for i := range txs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = f.FetchTxFromBlock(displayTxid(txs[i]), testBlockHash(i+1))
			_, _ = f.LookupCachedTx(displayTxid(txs[i]))
		}(i)
	}
	wg.Wait()
	if f.cacheBytes > budget {
		t.Fatalf("cache bytes = %d, want <= %d", f.cacheBytes, budget)
	}
}

func blockTestTx(tag byte) *wire.MsgTx {
	tx := wire.NewMsgTx(1)
	prev := chainhash.Hash{}
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&prev, 0), []byte{tag}))
	tx.AddTxOut(wire.NewTxOut(1, []byte{0x6a, tag}))
	return tx
}

func cachedTxBytes(tx *wire.MsgTx) int64 {
	return int64(tx.SerializeSize()+len(displayTxid(tx))) + blockCacheEntryOverhead + blockCacheBlockOverhead
}

func testBlockHash(n int) string { return fmt.Sprintf("%064x", n) }

func genesisBlock(t *testing.T) *wire.MsgBlock {
	t.Helper()
	const rawHex = "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7c0101000000010000000000000000000000000000000000000000000000000000000000000000ffffffff4d04ffff001d0104455468652054696d65732030332f4a616e2f32303039204368616e63656c6c6f72206f6e206272696e6b206f66207365636f6e64206261696c6f757420666f722062616e6b73ffffffff0100f2052a01000000434104678afdb0fe5548271967f1a67130b7105cd6a828e03909a67962e0ea1f61deb649f6bc3f4cef38c4f35504e51ec112de5c384df7ba0b8d578a4c702b6bf11d5fac00000000"
	raw, err := hex.DecodeString(rawHex)
	if err != nil {
		t.Fatal(err)
	}
	block := new(wire.MsgBlock)
	if err := block.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	return block
}

func pipeBlockPeer(t *testing.T, block *wire.MsgBlock) (*BlockTxFetcher, *Peer, <-chan error) {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		msg, _, err := wire.ReadMessage(server, protocolVersion, wire.MainNet)
		if err == nil {
			if _, ok := msg.(*wire.MsgGetData); !ok {
				err = fmt.Errorf("received %T, want getdata", msg)
			}
		}
		if err == nil {
			err = wire.WriteMessage(server, block, protocolVersion, wire.MainNet)
		}
		done <- err
	}()
	return NewBlockTxFetcher(nil, nil), &Peer{conn: client, network: wire.MainNet}, done
}
