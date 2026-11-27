package txsource

import (
	"context"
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
func (c *client) fetchRaw(ctx context.Context, txid string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.gate.refusal(c.name); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.rawPath(c.base, txid), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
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
