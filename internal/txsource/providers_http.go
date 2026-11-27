package txsource

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// maxProviderTxHexBytes mirrors internal/content/woc_limit.go's existing
// 32 MiB-of-hex cap for a raw-transaction reply (16 MiB of actual
// transaction bytes — already far past what WhatsOnChain serves for the
// large ordinal transactions near that size), applied here to every
// configured provider the same way: defense in depth against a
// misbehaving or spoofed upstream streaming an unbounded body into memory.
const maxProviderTxHexBytes = 32 << 20

// maxProviderMetadataBytes caps a provider's proof reply. It is never
// served as content — only parsed into a handful of hashes and an index —
// so a far smaller cap than maxProviderTxHexBytes is plenty.
const maxProviderMetadataBytes = 1 << 20

// errProviderNotFound is this package's internal "this provider doesn't
// have it" signal; FetchRawTx/FetchProof convert it (and every other
// per-provider failure) into "try the next one".
var errProviderNotFound = errors.New("txsource: provider returned 404")

// tscProof is the TSC-ish merkle-proof shape WhatsOnChain, BananaBlocks
// and Bitails all answer with — the same four fields (index, txOrId,
// target, nodes). WhatsOnChain wraps it in a one-element JSON array; the
// other two return the object directly (endpoint.proofIsArray tells
// decodeProof which). BananaBlocks additionally sends targetType
// ("merkleRoot"); its absence (WhatsOnChain, Bitails) means target is the
// block hash, matching the original WhatsOnChain-only code's assumption.
// Bitails also sends an extra "__meta" field (deprecation/pruning
// notices); encoding/json ignores fields a struct doesn't declare.
// Confirmed against each provider's live API — see testdata/ for the
// fixtures this was built from.
type tscProof struct {
	Index      uint64   `json:"index"`
	TxOrID     string   `json:"txOrId"`
	TargetType string   `json:"targetType"`
	Target     string   `json:"target"`
	Nodes      []string `json:"nodes"`
}

// fetchRaw gets and decodes txid's raw transaction hex from this
// provider, paced by its gate.
func (c *client) fetchRaw(txid string) ([]byte, error) {
	if !c.gate.allow() {
		return nil, ErrMiss
	}
	resp, err := c.http.Get(c.rawPath(c.base, txid)) //nolint:noctx // bounded by the client's own Timeout
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if err := c.statusOK(resp); err != nil {
		return nil, err
	}
	body, err := readLimited(resp.Body, maxProviderTxHexBytes)
	if err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(body)))
	if err != nil {
		return nil, fmt.Errorf("decode hex: %w", err)
	}
	return raw, nil
}

// fetchProof gets and parses txid's merkle proof from this provider,
// paced by its gate, and sanity-checks that the proof actually names this
// txid before handing it back (cheap, not a substitute for the real SPV
// verification that happens once a BEEF is built).
func (c *client) fetchProof(txid string) (*Proof, error) {
	if !c.gate.allow() {
		return nil, ErrMiss
	}
	resp, err := c.http.Get(c.proofPath(c.base, txid)) //nolint:noctx // bounded by the client's own Timeout
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if err := c.statusOK(resp); err != nil {
		return nil, err
	}
	body, err := readLimited(resp.Body, maxProviderMetadataBytes)
	if err != nil {
		return nil, err
	}

	tsc, err := c.decodeProof(body)
	if err != nil {
		return nil, err
	}
	if len(tsc.Nodes) == 0 {
		return nil, fmt.Errorf("provider returned an empty proof")
	}
	if tsc.TxOrID != "" && !strings.EqualFold(tsc.TxOrID, txid) {
		return nil, fmt.Errorf("provider's proof names a different tx")
	}
	return &Proof{
		Index:        tsc.Index,
		Nodes:        tsc.Nodes,
		TargetHash:   tsc.Target,
		TargetIsHash: tsc.TargetType == "" || strings.EqualFold(tsc.TargetType, "blockHash") || strings.EqualFold(tsc.TargetType, "hash"),
		Source:       c.name,
	}, nil
}

// bananaBlocksSpend is BananaBlocks' GET .../txo/{txid}/{vout}/spend 200
// body. Confirmed live 2026-11-26 against both a spent and an unspent
// mainnet outpoint — see testdata/bananablocks_spend_*.json. spendScope is
// "confirmed" once the spending transaction itself is mined; any other
// value (unset included) is treated as not yet confirmed, the same way
// internal/spendwatch/woc.go only trusts WhatsOnChain's own
// status=="confirmed".
type bananaBlocksSpend struct {
	Spent      bool   `json:"spent"`
	SpentTxid  string `json:"spentTxid"`
	SpendScope string `json:"spendScope"`
}

// bitailsOutputStatus is Bitails' GET .../tx/{txid}/output/{i}/status 200
// body. Confirmed live 2026-11-26 — see testdata/bitails_status_*.json.
// Bitails' own reply carries a deprecation notice ("The outputs spentIn
// are no longer available"): a spent output and a nonexistent one both
// answer status":"unknown" with no spent field at all, so this endpoint,
// as deployed today, can confirm "unspent" (status":"exists", spent:false)
// but never supplies a spending txid — see decodeSpent and the package
// doc on what that means for the second opinion.
type bitailsOutputStatus struct {
	Status string `json:"status"`
	Spent  *bool  `json:"spent"`
}

// spentStatus gets and parses txid:vout's spent status from this provider,
// paced by c.gate exactly like fetchRaw/fetchProof.
func (c *client) spentStatus(txid string, vout uint32) (bool, string, bool, error) {
	if !c.gate.allow() {
		return false, "", false, ErrMiss
	}
	resp, err := c.http.Get(c.spentPath(c.base, txid, vout)) //nolint:noctx // bounded by the client's own Timeout
	if err != nil {
		return false, "", false, err
	}
	defer resp.Body.Close()

	if c.name == WhatsOnChain && resp.StatusCode == http.StatusNotFound {
		// WhatsOnChain's spent-output endpoint answers 404 for an unspent
		// output — the one place a 404 is not this package's usual "this
		// provider doesn't have it" (statusOK below, unchanged, still
		// treats a 404 as errProviderNotFound for every other endpoint,
		// WhatsOnChain's raw-tx/proof fetches included).
		return false, "", false, nil
	}
	if err := c.statusOK(resp); err != nil {
		return false, "", false, err
	}
	body, err := readLimited(resp.Body, maxProviderMetadataBytes)
	if err != nil {
		return false, "", false, err
	}
	return c.decodeSpent(body)
}

// whatsOnChainSpent is WhatsOnChain's GET /tx/{txid}/{vout}/spent 200
// body: the spending input's txid and vin, and a status that is
// "confirmed" once the spending transaction itself is mined — a 404
// (handled in spentStatus before this is reached) is this endpoint's
// unspent answer, not an error. Same shape and the same confirmed rule
// internal/spendwatch's own built-in WhatsOnChain client (woc.go) already
// parses for its separate fallback path.
type whatsOnChainSpent struct {
	TxID   string `json:"txid"`
	Status string `json:"status"`
}

// decodeSpent parses body per this client's provider. BananaBlocks and
// WhatsOnChain always name a spender when spent. Bitails only ever usably
// confirms "unspent" (status":"exists", spent:false); anything else from
// it — "unknown", or a hypothetical spent:true with no spending txid field
// to check — is not a usable answer and comes back as an error, never
// guessed at.
func (c *client) decodeSpent(body []byte) (bool, string, bool, error) {
	switch c.name {
	case WhatsOnChain:
		var r whatsOnChainSpent
		if err := json.Unmarshal(body, &r); err != nil {
			return false, "", false, fmt.Errorf("decode spent reply: %w", err)
		}
		spender := strings.ToLower(r.TxID)
		if !ValidTxid(spender) {
			return false, "", false, fmt.Errorf("provider reported spent without a usable spending txid")
		}
		return true, spender, r.Status == "confirmed", nil
	case BananaBlocks:
		var r bananaBlocksSpend
		if err := json.Unmarshal(body, &r); err != nil {
			return false, "", false, fmt.Errorf("decode spend status: %w", err)
		}
		if !r.Spent {
			return false, "", false, nil
		}
		spender := strings.ToLower(r.SpentTxid)
		if !ValidTxid(spender) {
			return false, "", false, fmt.Errorf("provider reported spent without a usable spending txid")
		}
		return true, spender, r.SpendScope == "confirmed", nil
	case Bitails:
		var r bitailsOutputStatus
		if err := json.Unmarshal(body, &r); err != nil {
			return false, "", false, fmt.Errorf("decode output status: %w", err)
		}
		if r.Status == "exists" && r.Spent != nil && !*r.Spent {
			return false, "", false, nil
		}
		return false, "", false, fmt.Errorf("provider's output status does not usably confirm either way")
	default:
		return false, "", false, fmt.Errorf("spent status is not configured for %s", c.name)
	}
}

// decodeProof unwraps the array (WhatsOnChain) or decodes the object
// directly (BananaBlocks, Bitails), per this client's endpoint shape.
func (c *client) decodeProof(body []byte) (tscProof, error) {
	if c.proofIsArray {
		var arr []tscProof
		if err := json.Unmarshal(body, &arr); err != nil {
			return tscProof{}, fmt.Errorf("decode proof array: %w", err)
		}
		if len(arr) == 0 {
			return tscProof{}, fmt.Errorf("provider returned no proof")
		}
		return arr[0], nil
	}
	var tsc tscProof
	if err := json.Unmarshal(body, &tsc); err != nil {
		return tscProof{}, fmt.Errorf("decode proof: %w", err)
	}
	return tsc, nil
}

// statusOK maps an HTTP response's status to this package's own control
// flow: 200 continues, 404 is a clean "doesn't have it", 429 starts this
// client's cool-down (see gate.rateLimited) before reporting a miss, and
// anything else is a plain error (still just a miss to FetchRawTx/
// FetchProof's caller, which tries the next provider regardless).
func (c *client) statusOK(resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		return errProviderNotFound
	case http.StatusTooManyRequests:
		c.gate.rateLimited(retryAfter(resp.Header.Get("Retry-After")))
		return ErrMiss
	default:
		return fmt.Errorf("provider returned HTTP %d", resp.StatusCode)
	}
}

// readLimited reads r, failing once more than max bytes have come through.
func readLimited(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("response exceeds %d bytes", max)
	}
	return b, nil
}

// retryAfter reads a Retry-After header given in seconds, mirroring
// internal/spendwatch/woc.go's helper of the same name, including its
// one-hour cap.
func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	if n > 3600 {
		n = 3600
	}
	return time.Duration(n) * time.Second
}
