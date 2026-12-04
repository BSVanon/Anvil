package spv

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// HeightForHashLookup resolves a block's height from its hash. It is the
// same method internal/headers.Store already exposes (and the same
// package-qualified type internal/api's headerStore interface already
// names it with — see internal/api/server.go). Defined here (rather than
// importing internal/headers) purely to avoid spv depending on headers;
// *headers.Store satisfies it structurally.
type HeightForHashLookup interface {
	HeightForHash(*p2pchainhash.Hash) (uint32, error)
}

// HeaderLookup is the part of this node's own header chain a ProofFetcher
// checks a provider-list proof against before using it: HeightForHash, to
// resolve the height of the block a proof names, and IsValidRootForHeight,
// to confirm the proof's merkle root is the header root at that height (see
// fetcher_proofcheck.go). *headers.Store satisfies it structurally.
type HeaderLookup interface {
	HeightForHashLookup
	IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error)
}

// ProofFetcher fetches raw transactions and merkle proofs from external
// sources (ARC, WhatsOnChain, and — once SetTxFolder/SetProviders wire
// them — a local tx folder and an outside provider list; see
// internal/txsource) and builds Atomic BEEF envelopes. This is a
// stateless service — caching is handled by the caller (typically via ProofStore).
type ProofFetcher struct {
	arcClient  *txrelay.ARCClient
	httpClient *http.Client
	logger     *slog.Logger
	wocBaseURL string // overridable for testing; defaults to WoC mainnet
	wocBaseSet bool

	// folder, providers and headerLookup are optional. With all three nil
	// (the default, and any caller that never calls their setters) the
	// sources are the original ones: the raw tx from WhatsOnChain, the
	// height from ARC then WhatsOnChain, and the proof from ARC then
	// WhatsOnChain's TSC endpoint (see fetcher_providers.go's fetchRawTx and
	// fetchHeightAndProof). That path still differs from the original in
	// three ways: the proof's leaf is the requested txid, never the reply's
	// own txOrId; a malformed proof node is an error, not a panic; and
	// WhatsOnChain's tx info counts as a definitive "unconfirmed" only when
	// it names the requested txid. A provider-list proof is used only once
	// it checks out against headerLookup, so with providers set and
	// headerLookup nil no provider-list proof is ever used.
	folder       *txsource.FolderSource
	providers    *txsource.Providers
	headerLookup HeaderLookup

	// folderWarn rate-limits the folder-mismatch warning, per txid.
	folderWarn *warnLimiter
}

// newFetcherHTTPClient is the fetcher's client: a netguard Trusted client
// (the proof providers are operator-configured), 30s, following redirects
// only within the same host.
func newFetcherHTTPClient() *http.Client {
	client := netguard.TrustedClient(netguard.TimeoutOptions(30 * time.Second))
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return client
}

// NewProofFetcher creates a proof fetcher. arcClient may be nil (WoC-only mode).
func NewProofFetcher(arcClient *txrelay.ARCClient, logger *slog.Logger) *ProofFetcher {
	return &ProofFetcher{
		arcClient:  arcClient,
		httpClient: newFetcherHTTPClient(),
		logger:     logger,
		wocBaseURL: "https://api.whatsonchain.com/v1/bsv/main",
		folderWarn: newWarnLimiter(folderWarnInterval, folderWarnMaxKeys),
	}
}

// SetBaseURL overrides the WoC base URL (for testing).
func (f *ProofFetcher) SetBaseURL(base string) {
	f.wocBaseURL = base
	f.wocBaseSet = true
}

// SetTxFolder wires a local transaction folder (internal/txsource), read
// before every other raw-transaction source. nil disables it.
func (f *ProofFetcher) SetTxFolder(folder *txsource.FolderSource) {
	f.folder = folder
}

// SetProviders wires the outside provider list (internal/txsource), used
// for both the raw transaction and, after ARC, the merkle proof. nil (the
// default) keeps this fetcher's original ARC+WhatsOnChain-only behavior.
func (f *ProofFetcher) SetProviders(providers *txsource.Providers) {
	f.providers = providers
}

// SetHeaderLookup gives the fetcher this node's own header chain
// (*headers.Store satisfies HeaderLookup). Every provider-list proof is
// checked against it before it is used: its height comes from its
// block-hash target through HeightForHash, or from the height ARC or
// WhatsOnChain gave, and the merkle root it computes must be the header
// root at that height (see fetcher_proofcheck.go). Consumers still verify
// the BEEF built from it, as before. nil (the default) means no
// provider-list proof is ever used. ARC's own merkle path, and the
// WhatsOnChain-only path used when no provider list is set, do not depend
// on it.
func (f *ProofFetcher) SetHeaderLookup(lookup HeaderLookup) {
	f.headerLookup = lookup
}

// BEEF source constants — identifies which upstream supplied a fetched proof.
// "cached" is set by the caller when the ProofStore was hit directly; the fetcher
// itself never returns "cached" because it only runs on cache miss.
const (
	BEEFSourceCached = "cached"
	BEEFSourceARC    = "arc"
	BEEFSourceWoC    = "woc"
)

// FetchBEEF fetches a raw transaction and its merkle proof from external
// sources, builds Atomic BEEF, and returns the binary plus the source
// ("arc", "woc", or — once SetProviders is wired — another configured
// provider's name) that supplied the merkle proof. Returns an error if the
// transaction is not found or has no confirmed proof yet.
func (f *ProofFetcher) FetchBEEF(txid string) ([]byte, string, error) {
	// 1. Fetch raw transaction hex: local folder → provider list (or, with
	// neither configured, the original WhatsOnChain-only path).
	rawHex, err := f.fetchRawTx(txid)
	if err != nil {
		return nil, "", fmt.Errorf("fetch raw tx: %w", err)
	}

	// 2. Parse to get the Transaction object
	rawBytes, err := hex.DecodeString(rawHex)
	if err != nil {
		return nil, "", fmt.Errorf("decode raw tx hex: %w", err)
	}
	tx, err := transaction.NewTransactionFromBytes(rawBytes)
	if err != nil {
		return nil, "", fmt.Errorf("parse raw tx: %w", err)
	}

	// 3+4. Resolve block height and merkle proof together — see
	// fetcher_providers.go's fetchHeightAndProof for the fallback chain
	// (ARC, then WhatsOnChain, then, once configured, the provider list
	// and this node's own header store).
	blockHeight, merkleHex, source, err := f.fetchHeightAndProof(txid)
	if err != nil {
		return nil, "", err
	}

	// 5. Build Atomic BEEF
	beefBytes, err := buildBEEF(tx, merkleHex)
	if err != nil {
		return nil, "", fmt.Errorf("build BEEF: %w", err)
	}

	f.logger.Info("fetched BEEF on demand", "txid", txid, "block", blockHeight, "size", len(beefBytes), "source", source)
	return beefBytes, source, nil
}

// TxStatusResult is the resolved chain status of a txid from upstream sources.
// Found distinguishes "known to the network (mempool or mined)" from "not found".
// Status carries a canonical ARC-style txStatus string (passed through verbatim
// when ARC answered; synthesized as MINED/SEEN_ON_NETWORK from a block-height-only
// source). This is a lightweight status probe — it does NOT build or verify a
// merkle proof (use FetchBEEF for that).
type TxStatusResult struct {
	Found         bool   // tx is known to an upstream (mempool or mined)
	Mined         bool   // tx has a confirmed block height
	BlockHeight   uint32 // block height if mined, else 0
	BlockEvidence bool   `json:"-"` // upstream supplied a block hash, confirmations, or an unusable positive height
	Status        string // canonical ARC txStatus (e.g. MINED, SEEN_ON_NETWORK)
	Source        string // upstream that answered: BEEFSourceARC | BEEFSourceWoC
}

// syntheticStatus maps a block-height-only signal (WhatsOnChain has no status
// string) onto the minimal canonical ARC txStatus vocabulary.
func syntheticStatus(mined bool) string {
	if mined {
		return "MINED"
	}
	return "SEEN_ON_NETWORK"
}

// TxStatus resolves whether a txid is mined and at what height, trying ARC first
// (fast, no external explorer) then WhatsOnChain. When ARC answers, its canonical
// txStatus is passed through verbatim (so DOUBLE_SPEND_ATTEMPTED,
// MINED_IN_STALE_BLOCK, etc. surface); the WoC fallback synthesizes
// MINED/SEEN_ON_NETWORK. A returned error means both sources were unusable
// (upstream outage) — callers should surface that as a 5xx, NOT as "not found".
// A found-but-unmined tx returns {Found:true} with a nil error; a genuinely
// unknown tx returns {Found:false} with a nil error.
//
// TxStatus never consults the local tx folder or the outside provider list
// (SetTxFolder/SetProviders) — it is an unverified status probe that payment
// flows rely on, and its sources stay exactly ARC then WhatsOnChain, same as
// before those fields existed.
func (f *ProofFetcher) TxStatus(txid string) (*TxStatusResult, error) {
	return f.TxStatusContext(context.Background(), txid)
}

// TxStatusContext is TxStatus with caller cancellation threaded through ARC
// and the WhatsOnChain fallback.
func (f *ProofFetcher) TxStatusContext(ctx context.Context, txid string) (*TxStatusResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// ARC first — if ARC knows the tx at all, its response is authoritative for
	// status/height. An ARC error (404 unknown, or unreachable) falls through to
	// WoC rather than being treated as "not found".
	if f.arcClient != nil {
		if arcResp, err := f.arcClient.QueryStatusContext(ctx, txid); err == nil && arcResp != nil {
			status := arcResp.Status
			// "Mined" means confirmed on the ACTIVE chain. ARC's MINED is
			// active-chain; MINED_IN_STALE_BLOCK (and every other status) may
			// carry a blockHeight but is NOT an active-chain confirmation — so a
			// blockHeight>0 heuristic would wrongly report confirmations for an
			// orphaned tx. A lifecycle answer without a status is never found;
			// ARCClient rejects that shape before it reaches this layer.
			mined := status == "MINED" && arcResp.BlockHeight > 0
			blockHeight := uint32(0)
			if mined {
				blockHeight = arcResp.BlockHeight
			}
			return &TxStatusResult{
				Found:       true,
				Mined:       mined,
				BlockHeight: blockHeight,
				// A block hash or height on any status names a block, even
				// when the status itself is not an active-chain MINED.
				BlockEvidence: arcResp.BlockHash != "" || arcResp.BlockHeight > 0,
				Status:        status,
				Source:        BEEFSourceARC,
			}, nil
		}
	}
	return f.txStatusFromWoC(ctx, txid)
}

// txStatusFromWoC resolves tx status from WhatsOnChain's tx-info endpoint.
// A 404 is a definitive "not found" (nil error); any other non-200 is an
// upstream failure (returned as an error so the caller emits a 5xx).
func (f *ProofFetcher) txStatusFromWoC(ctx context.Context, txid string) (*TxStatusResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	url := f.wocBaseURL + "/tx/" + txid
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("WoC tx info request: %w", err)
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("WoC tx info request: %w", err)
	}
	defer drainAndCloseBody(resp.Body)

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read WoC tx info: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return &TxStatusResult{Found: false}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("WoC returned %d", resp.StatusCode)
	}

	var info struct {
		BlockHeight   int64  `json:"blockheight"`
		BlockHash     string `json:"blockhash"`
		Confirmations int64  `json:"confirmations"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("parse WoC tx info: %w", err)
	}
	blockEvidence := info.BlockHash != "" || info.Confirmations > 0 || info.BlockHeight > int64(^uint32(0))
	// Present in WoC but blockheight <= 0 (or out of uint32 range) = mempool/unconfirmed.
	if info.BlockHeight <= 0 || info.BlockHeight > int64(^uint32(0)) {
		return &TxStatusResult{Found: true, Mined: false, BlockEvidence: blockEvidence, Status: syntheticStatus(false), Source: BEEFSourceWoC}, nil
	}
	return &TxStatusResult{Found: true, Mined: true, BlockHeight: uint32(info.BlockHeight), BlockEvidence: blockEvidence, Status: syntheticStatus(true), Source: BEEFSourceWoC}, nil
}

// fetchBlockHeight determines the confirmed block height for a txid.
// Tries ARC first, falls back to WoC tx info. (0, nil) is a definitive
// "unconfirmed", which fetchHeightAndProof acts on by asking no provider
// for a proof. WhatsOnChain's reply counts as that only when it is its
// record of this very transaction: a reply with no confirmed height that
// does not name txid ({}, null, an error object, another tx's record) is an
// error, so the provider list still gets its turn.
func (f *ProofFetcher) fetchBlockHeight(ctx context.Context, txid string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Try ARC
	if f.arcClient != nil {
		arcResp, err := f.arcClient.QueryStatusContext(ctx, txid)
		if err == nil && arcResp.BlockHeight > 0 {
			return arcResp.BlockHeight, nil
		}
	}

	// Fall back to WoC. Once the shared provider list is wired, this goes
	// through its WhatsOnChain client and gate, including its 429 hold.
	var body []byte
	var err error
	if f.providers != nil {
		base := ""
		if f.wocBaseSet {
			base = f.wocBaseURL
		}
		body, err = f.providers.FetchWhatsOnChainTxInfo(ctx, txid, base)
		if err != nil {
			return 0, fmt.Errorf("WoC tx info request: %w", err)
		}
	} else {
		url := f.wocBaseURL + "/tx/" + txid
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if reqErr != nil {
			return 0, fmt.Errorf("WoC tx info request: %w", reqErr)
		}
		resp, reqErr := f.httpClient.Do(req)
		if reqErr != nil {
			return 0, fmt.Errorf("WoC tx info request: %w", reqErr)
		}
		defer drainAndCloseBody(resp.Body)
		body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return 0, fmt.Errorf("read WoC tx info: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("WoC returned %d", resp.StatusCode)
		}
	}

	var info struct {
		Txid        string `json:"txid"`
		BlockHeight int64  `json:"blockheight"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return 0, fmt.Errorf("parse WoC tx info: %w", err)
	}
	if info.BlockHeight > int64(^uint32(0)) {
		return 0, errors.New("WoC tx info gave a block height out of range")
	}
	if info.BlockHeight > 0 {
		return uint32(info.BlockHeight), nil
	}
	if !strings.EqualFold(info.Txid, txid) {
		return 0, errors.New("WoC tx info has no confirmed height and is not a record of this transaction")
	}
	return 0, nil // unconfirmed
}

// buildBEEF constructs Atomic BEEF from a parsed transaction and BRC-74 merkle path hex.
func buildBEEF(tx *transaction.Transaction, merklePathHex string) ([]byte, error) {
	mp, err := transaction.NewMerklePathFromHex(merklePathHex)
	if err != nil {
		return nil, fmt.Errorf("parse merkle path: %w", err)
	}
	tx.MerklePath = mp

	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, fmt.Errorf("build beef from tx: %w", err)
	}
	atomicBytes, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		return nil, fmt.Errorf("serialize atomic BEEF: %w", err)
	}
	return atomicBytes, nil
}
