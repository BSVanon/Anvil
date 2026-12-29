// Package content serves on-chain inscription data directly from Anvil nodes.
// Eliminates GorillaPool's CDN as a single point of failure for react-onchain
// and all 1Sat ordinal content. Any Anvil node becomes a decentralized CDN.
//
// See STRATEGIC_TOPICS.md Topic 1 and TODO_REMAINING.md.
package content

import (
	"container/list"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// contentNotFoundBody is the one public body of every /content not-found
// answer. A real miss and a request refused by content scope share it, so it
// names neither the parse step nor the output that failed.
const contentNotFoundBody = "content not found"

func writeContentNotFound(w http.ResponseWriter, status int) {
	http.Error(w, contentNotFoundBody, status)
}

// inscription holds parsed inscription data.
type inscription struct {
	ContentType string
	Data        []byte
	FetchedAt   time.Time
}

// TxSource fetches raw transaction hex by txid. Implemented by p2p.TxFetcher.
type TxSource interface {
	FetchRawTx(txid string) (string, error)
}

// BlockTxSource fetches a tx by downloading its containing block. Implemented by p2p.BlockTxFetcher.
type BlockTxSource interface {
	FetchTxFromBlock(txid string, blockHashHex string) (string, error)
	LookupCachedTx(txid string) (string, bool)
}

type blockCacheStatusSource interface {
	BlockCached(blockHashHex string) bool
}

// Server serves inscription content with a bounded TTL cache.
type Server struct {
	wocURL              string
	p2pSource           TxSource                // individual tx fetch via P2P
	blockSource         BlockTxSource           // block-based tx fetch via P2P (fallback for large txs)
	headerLookup        func(height int) string // returns block hash for height
	cache               map[string]*cacheEntry
	cacheOrder          *list.List
	cacheBytes          int64
	cacheMaxBytes       int64
	mu                  sync.RWMutex
	maxAge              time.Duration
	client              *http.Client
	txidMismatchLimiter *txidMismatchLimiter // per-Server rate limit state; see txid_verify.go
	// versions answers ?seq requests; see seq.go.
	versions atomic.Pointer[versionHook]
	// policy is [content] serve when it is not "all"; see serve_gate.go.
	policy atomic.Pointer[servePolicy]

	// txFolder and providers are the two optional outside-WhatsOnChain
	// raw-tx sources from internal/txsource, wired by SetTxFolder/
	// SetProviders. Both nil (the default, and every existing caller of
	// NewServer that never calls these setters) keeps fetchRawTx's
	// behavior exactly as it was before this field existed. See fetch.go.
	txFolder  *txsource.FolderSource
	providers *txsource.Providers
}

// SetTxFolder wires a local transaction folder (internal/txsource), read
// before every other source in fetchRawTx. nil disables it.
func (s *Server) SetTxFolder(f *txsource.FolderSource) { s.txFolder = f }

// SetProviders wires the outside provider list (internal/txsource),
// tried in fetchRawTx in place of today's single WhatsOnChain-only step
// when set. nil keeps the original WhatsOnChain-only behavior, driven by
// wocURL.
func (s *Server) SetProviders(p *txsource.Providers) { s.providers = p }

// NewServer creates a content server.
func NewServer(wocURL string, p2pSource TxSource, blockSource BlockTxSource, headerLookup func(int) string) *Server {
	if wocURL == "" {
		wocURL = chainnet.Active().WhatsOnChainURL
	}
	return &Server{
		wocURL:              wocURL,
		p2pSource:           p2pSource,
		blockSource:         blockSource,
		headerLookup:        headerLookup,
		cache:               make(map[string]*cacheEntry),
		cacheOrder:          list.New(),
		cacheMaxBytes:       DefaultCacheMaxBytes,
		maxAge:              24 * time.Hour,
		client:              netguard.TrustedClient(netguard.TimeoutOptions(15 * time.Second)),
		txidMismatchLimiter: newTxidMismatchLimiter(),
	}
}

// SetOperationalPolicy applies the restart-time cache and upstream timeout policy.
func (s *Server) SetOperationalPolicy(cacheTTL, fetchTimeout time.Duration) {
	if cacheTTL > 0 {
		s.maxAge = cacheTTL
	}
	if fetchTimeout > 0 {
		s.client.Timeout = fetchTimeout
	}
}

// BootstrapBlock pre-fetches an entire block by hash via P2P, caching all transactions.
// GET /content/block/{blockHash} — call once to bootstrap inscriptions from a known block.
func (s *Server) BootstrapBlock(w http.ResponseWriter, r *http.Request) {
	blockHash := r.PathValue("blockHash")
	if len(blockHash) != 64 {
		http.Error(w, "invalid block hash", http.StatusBadRequest)
		return
	}
	if s.blockSource == nil {
		http.Error(w, "block fetching not configured", http.StatusServiceUnavailable)
		return
	}

	// Use a dummy txid — FetchTxFromBlock downloads the whole block and caches all txs
	_, err := s.blockSource.FetchTxFromBlock("0000000000000000000000000000000000000000000000000000000000000000", blockHash)
	// Error is expected (dummy txid won't be found) — but the block may now be cached.
	if err != nil && !strings.Contains(err.Error(), "not found in block") && !strings.Contains(err.Error(), "not found in cached block") {
		slog.Warn("content block fetch failed", "error_class", netguard.ErrorClass(err))
		writeFetchFailure(w, s.policy.Load(), "block fetch failed")
		return
	}

	cached := true
	if source, ok := s.blockSource.(blockCacheStatusSource); ok {
		cached = source.BlockCached(blockHash)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if cached {
		fmt.Fprintf(w, `{"status":"ok","block":"%s","cached":true,"message":"block cached, inscriptions now serveable"}`, blockHash)
		return
	}
	fmt.Fprintf(w, `{"status":"ok","block":"%s","cached":false,"message":"block fetched but not cached: over the content cache budget"}`, blockHash)
}

// ServeContent handles GET /content/{origin} where origin is txid_vout. A
// seq query or :seq suffix asks for a tracked version (seq.go).
func (s *Server) ServeContent(w http.ResponseWriter, r *http.Request) {
	s.serveContent(w, r, true)
}

func (s *Server) serveContent(w http.ResponseWriter, r *http.Request, directoryRedirect bool) {
	raw := r.PathValue("origin")
	locator, seq, versioned, err := parseContentPointer(r, raw)
	if err != nil {
		http.Error(w, "invalid seq: want -1 or a version number", http.StatusBadRequest)
		return
	}
	if versioned {
		s.serveVersion(w, r, locator, seq, directoryRedirect)
		return
	}
	if locator == "" {
		http.Error(w, "missing origin", http.StatusBadRequest)
		return
	}
	outpoint, ok := versionOrigin(locator)
	if !ok {
		http.Error(w, "invalid txid", http.StatusBadRequest)
		return
	}
	txid, vout, _ := strings.Cut(outpoint, "_")
	p := s.policy.Load()
	if p != nil {
		if txid, vout, ok = p.gatePlain(w, txid, vout); !ok {
			return
		}
	}
	cacheKey := txid + "_" + vout

	// Check cache
	s.mu.RLock()
	cached, ok := s.cache[cacheKey]
	s.mu.RUnlock()
	if ok && time.Since(cached.FetchedAt) < s.maxAge {
		if directoryRedirect && redirectDirectoryIndex(w, r, defaultContentType(cached.ContentType)) {
			return
		}
		serveInscription(w, r, cached.inscription)
		return
	}

	// Fetch raw tx from WoC
	rawHex, err := s.fetchRawTx(r.Context(), txid)
	if err != nil {
		slog.Warn("content transaction fetch failed", "error_class", netguard.ErrorClass(err))
		writeFetchFailure(w, p, "fetch failed")
		return
	}

	// Parse inscription from the specified output
	insc, err := parseInscription(rawHex, vout)
	if err != nil {
		slog.Debug("content inscription parse failed", "error_class", netguard.ErrorClass(err))
		writeContentNotFound(w, http.StatusNotFound)
		return
	}

	s.storeInscription(cacheKey, insc)

	if directoryRedirect && redirectDirectoryIndex(w, r, defaultContentType(insc.ContentType)) {
		return
	}
	serveInscription(w, r, insc)
}

// storeInscription, Inscription and defaultContentType — the gateway
// mechanism's content seam — live in inscription_seam.go.

func serveInscription(w http.ResponseWriter, r *http.Request, insc *inscription) {
	w.Header().Set("Content-Type", defaultContentType(insc.ContentType))
	w.Header().Set("Cache-Control", ImmutableCacheControl)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeCounted(w, r, insc.Data)
}

// fetchRawTx, findBlockHash, tryWoCStatus, tryWoCProof, tryWoCConfirmation
// and fetchRawTxFromWoC — the remote-fetch logic ServeContent calls into —
// live in fetch.go.

// parseInscription extracts inscription data from a specific transaction output.
// Parses the raw tx to find the exact output at voutStr, then checks for inscription data.
// Supports two formats:
//   - 1Sat Ordinal: a BRC-160 envelope, OP_FALSE OP_IF "ord" OP_1 <content-type> OP_0 <data> OP_ENDIF
//   - B:// Protocol: OP_RETURN <B-prefix> <data> <content-type> <encoding>
func parseInscription(rawTxHex string, voutStr string) (*inscription, error) {
	txBytes, err := hex.DecodeString(rawTxHex)
	if err != nil {
		return nil, fmt.Errorf("invalid hex: %w", err)
	}

	vout, err := strconv.Atoi(voutStr)
	if err != nil {
		return nil, fmt.Errorf("invalid vout: %w", err)
	}
	script, err := extractOutputScript(txBytes, vout)
	if err != nil {
		return nil, fmt.Errorf("extract output %d: %w", vout, err)
	}

	// Try a 1Sat Ordinal envelope first (BRC-160; see ord_envelope.go)
	env, ok, err := parseOrdEnvelopeTx(txBytes, vout)
	if err != nil {
		return nil, fmt.Errorf("parse transaction: %w", err)
	}
	if ok {
		return &inscription{ContentType: env.ContentType, Data: env.Body, FetchedAt: time.Now()}, nil
	}

	// Try B:// protocol (OP_RETURN based)
	if insc := tryParseBProtocol(script); insc != nil {
		return insc, nil
	}

	return nil, errNoInscription(strconv.Itoa(vout))
}

// errNoInscription is parseInscription's error for an output holding no
// inscription. It is log detail only: the public answer for this miss, and
// for a refusal by the serving switch (serve_gate.go), is contentNotFoundBody.
func errNoInscription(vout string) error {
	return fmt.Errorf("no inscription found in output %s", vout)
}

// extractOutputScript parses a raw Bitcoin transaction and returns the script at the given output index.
func extractOutputScript(tx []byte, vout int) ([]byte, error) {
	if len(tx) < 10 {
		return nil, fmt.Errorf("transaction too short")
	}

	pos := 4 // skip version (4 bytes)

	// Read input count (varint)
	inputCount, n := readVarInt(tx[pos:])
	pos += n

	// Skip all inputs
	if inputCount > uint64(len(tx)) {
		return nil, fmt.Errorf("input count %d exceeds tx length", inputCount)
	}
	for i := uint64(0); i < inputCount; i++ {
		pos += 32 // prev txid
		pos += 4  // prev vout
		scriptLen, n := readVarInt(tx[pos:])
		pos += n
		if scriptLen > uint64(len(tx)-pos) { // #nosec G115 // len()-pos is non-negative here
			return nil, fmt.Errorf("input %d script length exceeds tx boundary", i)
		}
		pos += int(scriptLen) // #nosec G115 // bounded by len(tx) via check above
		pos += 4              // sequence
		if pos > len(tx) {
			return nil, fmt.Errorf("input %d exceeds tx boundary", i)
		}
	}

	// Read output count (varint)
	outputCount, n := readVarInt(tx[pos:])
	pos += n

	if outputCount > uint64(len(tx)) {
		return nil, fmt.Errorf("output count %d exceeds tx length", outputCount)
	}
	if vout < 0 || uint64(vout) >= outputCount {
		return nil, fmt.Errorf("vout %d out of range (output count %d)", vout, outputCount)
	}

	// Read outputs until we reach the target vout
	for i := uint64(0); i < outputCount; i++ {
		if pos+8 > len(tx) {
			return nil, fmt.Errorf("output %d exceeds tx boundary", i)
		}
		pos += 8 // satoshi value (8 bytes)
		scriptLen, n := readVarInt(tx[pos:])
		pos += n

		if scriptLen > uint64(len(tx)-pos) { // #nosec G115 // len()-pos is non-negative here
			return nil, fmt.Errorf("output %d script length exceeds tx boundary", i)
		}

		if i == uint64(vout) {
			return tx[pos : pos+int(scriptLen)], nil // #nosec G115 // bounded by len(tx) via check above
		}
		pos += int(scriptLen) // #nosec G115 // bounded by len(tx) via check above
	}

	return nil, fmt.Errorf("output %d not found", vout)
}

// readVarInt reads a Bitcoin-style compact size integer.
func readVarInt(data []byte) (uint64, int) {
	if len(data) == 0 {
		return 0, 0
	}
	first := data[0]
	switch {
	case first < 0xfd:
		return uint64(first), 1
	case first == 0xfd:
		if len(data) < 3 {
			return 0, 1
		}
		return uint64(binary.LittleEndian.Uint16(data[1:3])), 3
	case first == 0xfe:
		if len(data) < 5 {
			return 0, 1
		}
		return uint64(binary.LittleEndian.Uint32(data[1:5])), 5
	default: // 0xff
		if len(data) < 9 {
			return 0, 1
		}
		return binary.LittleEndian.Uint64(data[1:9]), 9
	}
}
