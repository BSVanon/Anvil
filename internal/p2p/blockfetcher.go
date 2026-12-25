package p2p

import (
	"bytes"
	"container/list"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

const defaultBlockCacheMaxBytes int64 = 256 << 20
const blockCacheEntryOverhead int64 = 96
const blockCacheBlockOverhead int64 = 512

// BlockTxFetcher fetches transactions by downloading the containing block via P2P.
// Used when individual tx fetch fails (large ordinal inscriptions not served by APIs).
type BlockTxFetcher struct {
	addresses []string
	network   wire.BitcoinNet
	logger    *slog.Logger

	mu            sync.Mutex
	blockCache    map[string]*cachedBlock
	cacheOrder    *list.List
	cacheBytes    int64
	cacheMaxBytes int64

	downloadMu   sync.Mutex
	fetchBlockFn func(blockHash *chainhash.Hash) ([]*wire.MsgTx, error)
}

type cachedBlock struct {
	txs   map[string][]byte // display-order txid -> raw transaction bytes
	bytes int64
	elem  *list.Element
}

// NewBlockTxFetcher creates a block-based transaction fetcher.
func NewBlockTxFetcher(addresses []string, logger *slog.Logger) *BlockTxFetcher {
	if logger == nil {
		logger = slog.Default()
	}
	f := &BlockTxFetcher{
		addresses:     addresses,
		network:       chainnet.Active().WireNet,
		logger:        logger,
		blockCache:    make(map[string]*cachedBlock),
		cacheOrder:    list.New(),
		cacheMaxBytes: defaultBlockCacheMaxBytes,
	}
	f.fetchBlockFn = f.downloadBlock
	return f
}

// SetCacheMaxBytes sets the raw-block cache budget. Zero disables caching.
func (f *BlockTxFetcher) SetCacheMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cacheMaxBytes = maxBytes
	f.evictLocked()
}

// BlockCached reports whether a block remains in the raw-block cache.
func (f *BlockTxFetcher) BlockCached(blockHashHex string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.blockCache[blockHashHex]
	return ok
}

// FetchTxFromBlock fetches a transaction by downloading its containing block.
// blockHash is the hash of the block containing the transaction.
func (f *BlockTxFetcher) FetchTxFromBlock(txid string, blockHashHex string) (string, error) {
	if raw, found, cached := f.cachedTx(blockHashHex, txid); cached {
		if found {
			return hex.EncodeToString(raw), nil
		}
		return "", fmt.Errorf("tx %s not found in cached block %s", txid, shortHash(blockHashHex))
	}

	blockHash, err := chainhash.NewHashFromStr(blockHashHex)
	if err != nil {
		return "", fmt.Errorf("invalid block hash: %w", err)
	}

	// A download may take minutes. Cache lookups use only mu and do not wait here.
	f.downloadMu.Lock()
	defer f.downloadMu.Unlock()
	if raw, found, cached := f.cachedTx(blockHashHex, txid); cached {
		if found {
			return hex.EncodeToString(raw), nil
		}
		return "", fmt.Errorf("tx %s not found in cached block %s", txid, shortHash(blockHashHex))
	}
	txs, err := f.fetchBlockFn(blockHash)
	if err != nil {
		return "", err
	}
	return f.keepBlockAndFindTx(blockHashHex, txid, txs)
}

// LookupCachedTx searches all cached blocks for a txid. Returns raw hex if found.
func (f *BlockTxFetcher) LookupCachedTx(txid string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for blockHash, block := range f.blockCache {
		if raw, ok := block.txs[txid]; ok {
			return hex.EncodeToString(raw), true
		}
		if raw, ok := block.txs[reverseHex(txid)]; ok {
			f.logger.Debug("found tx with reversed hash", "txid", shortHash(reverseHex(txid)), "block", shortHash(blockHash))
			return hex.EncodeToString(raw), true
		}
	}
	return "", false
}

func (f *BlockTxFetcher) cachedTx(blockHashHex, txid string) ([]byte, bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	block, ok := f.blockCache[blockHashHex]
	if !ok {
		return nil, false, false
	}
	if raw, ok := block.txs[txid]; ok {
		return raw, true, true
	}
	raw, ok := block.txs[reverseHex(txid)]
	return raw, ok, true
}

func (f *BlockTxFetcher) keepBlockAndFindTx(blockHashHex, txid string, txs []*wire.MsgTx) (string, error) {
	var requestedRaw []byte
	var requestedFound bool
	bytesNeeded := blockCacheBlockOverhead
	for _, tx := range txs {
		key := displayTxid(tx)
		bytesNeeded += int64(tx.SerializeSize()+len(key)) + blockCacheEntryOverhead
		if key == txid || reverseHex(key) == txid {
			raw, err := serializeTx(tx)
			if err != nil {
				return "", err
			}
			requestedRaw, requestedFound = raw, true
		}
	}
	if len(txs) == 0 {
		return "", fmt.Errorf("block %s has no transactions", shortHash(blockHashHex))
	}
	f.mu.Lock()
	maxBytes := f.cacheMaxBytes
	f.mu.Unlock()
	if maxBytes > 0 && bytesNeeded <= maxBytes/2 {
		entries := make(map[string][]byte, len(txs))
		for _, tx := range txs {
			key := displayTxid(tx)
			raw := requestedRaw
			if key != txid && reverseHex(key) != txid {
				var err error
				raw, err = serializeTx(tx)
				if err != nil {
					return "", err
				}
			}
			entries[key] = raw
		}
		f.mu.Lock()
		// The budget can be reduced while this block is being decoded.
		if f.cacheMaxBytes > 0 && bytesNeeded <= f.cacheMaxBytes/2 {
			f.insertBlockLocked(blockHashHex, entries, bytesNeeded)
		}
		f.mu.Unlock()
	}
	if !requestedFound {
		return "", fmt.Errorf("tx %s not found in block %s (%d txs)", txid, shortHash(blockHashHex), len(txs))
	}
	return hex.EncodeToString(requestedRaw), nil
}

func (f *BlockTxFetcher) insertBlockLocked(blockHashHex string, txs map[string][]byte, bytesNeeded int64) {
	if old := f.blockCache[blockHashHex]; old != nil {
		f.cacheBytes -= old.bytes
		f.cacheOrder.Remove(old.elem)
	}
	block := &cachedBlock{txs: txs, bytes: bytesNeeded}
	block.elem = f.cacheOrder.PushBack(blockHashHex)
	f.blockCache[blockHashHex] = block
	f.cacheBytes += bytesNeeded
	f.evictLocked()
}

func (f *BlockTxFetcher) evictLocked() {
	for f.cacheOrder.Len() > 0 && (f.cacheMaxBytes == 0 || f.cacheBytes > f.cacheMaxBytes) {
		elem := f.cacheOrder.Front()
		blockHashHex := elem.Value.(string)
		block := f.blockCache[blockHashHex]
		delete(f.blockCache, blockHashHex)
		f.cacheOrder.Remove(elem)
		f.cacheBytes -= block.bytes
	}
}

func serializeTx(tx *wire.MsgTx) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, tx.SerializeSize()))
	if err := tx.Serialize(buf); err != nil {
		return nil, fmt.Errorf("serialize transaction: %w", err)
	}
	return buf.Bytes(), nil
}

func displayTxid(tx *wire.MsgTx) string { return tx.TxHash().String() }

func shortHash(hash string) string {
	if len(hash) > 16 {
		return hash[:16]
	}
	return hash
}

// reverseHex reverses a hex string byte-by-byte (e.g. "aabb" -> "bbaa").
func reverseHex(h string) string { return reverseHashHex(h) }

// reverseHashHex reverses a hex-encoded hash byte-by-byte.
// Converts between natural byte order and display (reversed) order.
func reverseHashHex(h string) string {
	if len(h)%2 != 0 {
		return h
	}
	b := make([]byte, len(h))
	for i := 0; i < len(h); i += 2 {
		b[len(h)-2-i] = h[i]
		b[len(h)-1-i] = h[i+1]
	}
	return string(b)
}

func (f *BlockTxFetcher) downloadBlock(blockHash *chainhash.Hash) ([]*wire.MsgTx, error) {
	for _, addr := range f.addresses {
		f.logger.Info("fetching block", "block", shortHash(blockHash.String()), "peer", addr)
		peer, err := Connect(addr, f.network, f.logger)
		if err != nil {
			f.logger.Debug("block fetch connect failed", "addr", addr, "error", err)
			continue
		}
		txs, err := f.fetchBlock(peer, blockHash)
		_ = peer.Close()
		if err == nil {
			return txs, nil
		}
		f.logger.Debug("block fetch failed", "addr", addr, "error", err)
	}
	return nil, fmt.Errorf("all peers failed to serve block %s", shortHash(blockHash.String()))
}

func (f *BlockTxFetcher) fetchBlock(peer *Peer, blockHash *chainhash.Hash) ([]*wire.MsgTx, error) {
	msg := wire.NewMsgGetData()
	inv := wire.NewInvVect(wire.InvTypeBlock, blockHash)
	if err := msg.AddInvVect(inv); err != nil {
		return nil, err
	}
	if err := peer.writeMsg(msg); err != nil {
		return nil, fmt.Errorf("send getdata: %w", err)
	}
	_ = peer.conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	for {
		wireMsg, _, err := wire.ReadMessage(peer.conn, protocolVersion, peer.network)
		if err != nil {
			return nil, fmt.Errorf("read block: %w", err)
		}
		switch m := wireMsg.(type) {
		case *wire.MsgBlock:
			if err := verifyBlock(blockHash, m); err != nil {
				return nil, err
			}
			return m.Transactions, nil
		case *wire.MsgPing:
			_ = peer.writeMsg(wire.NewMsgPong(m.Nonce))
		case *wire.MsgNotFound:
			return nil, fmt.Errorf("block not found by peer")
		default:
			f.logger.Debug("block fetch: ignoring", "cmd", wireMsg.Command())
		}
	}
}
