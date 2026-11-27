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

// fetchRaw gets and decodes txid's raw transaction hex from this provider,
// paced by its gate. jsonFallback selects WhatsOnChain's older /tx/{txid}
// object after its dedicated /hex endpoint did not yield verified bytes.
func (c *client) fetchRaw(ctx context.Context, txid string, jsonFallback bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.gate.refusal(c.name); err != nil {
		return nil, err
	}
	url := c.rawPath(c.base, txid)
	if jsonFallback {
		if c.name != WhatsOnChain {
			return nil, errors.New("JSON raw-transaction fallback is only available for WhatsOnChain")
		}
		url = c.base + "/tx/" + txid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)

	if err := c.statusOK(resp); err != nil {
		return nil, err
	}
	body, err := readLimited(resp.Body, maxProviderTxHexBytes)
	if err != nil {
		return nil, err
	}
	rawHex := strings.TrimSpace(string(body))
	if jsonFallback {
		var tx struct {
			Hex string `json:"hex"`
		}
		if err := json.Unmarshal(body, &tx); err != nil {
			return nil, fmt.Errorf("decode transaction JSON: %w", err)
		}
		rawHex = strings.TrimSpace(tx.Hex)
	}
	raw, err := hex.DecodeString(rawHex)
	if err != nil {
		return nil, fmt.Errorf("decode hex: %w", err)
	}
	return raw, nil
}

// fetchProof gets and parses txid's merkle proof from this provider,
// paced by its gate, and sanity-checks that the proof actually names this
// txid before handing it back (cheap, not a substitute for the real SPV
// verification that happens once a BEEF is built).
func (c *client) fetchProof(ctx context.Context, txid string) ([]Proof, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.gate.refusal(c.name); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.proofPath(c.base, txid), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)

	if err := c.statusOK(resp); err != nil {
		return nil, err
	}
	body, err := readLimited(resp.Body, maxProviderMetadataBytes)
	if err != nil {
		return nil, err
	}

	entries, err := c.decodeProof(body)
	if err != nil {
		return nil, err
	}
	proofs := make([]Proof, 0, len(entries))
	var firstErr error
	for _, tsc := range entries {
		proof, err := c.normalizeProof(tsc, txid)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		proofs = append(proofs, proof)
	}
	if len(proofs) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, errors.New("provider returned no proof")
	}
	return proofs, nil
}

func (c *client) normalizeProof(tsc tscProof, txid string) (Proof, error) {
	if len(tsc.Nodes) == 0 {
		return Proof{}, errors.New("provider returned an empty proof")
	}
	if tsc.TxOrID != "" && !strings.EqualFold(tsc.TxOrID, txid) {
		return Proof{}, errors.New("provider's proof names a different tx")
	}
	for _, node := range tsc.Nodes {
		if node == "*" {
			continue
		}
		if len(node) != 64 {
			return Proof{}, fmt.Errorf("provider proof node is %d characters, not 64 hex characters or \"*\"", len(node))
		}
		if _, err := hex.DecodeString(node); err != nil {
			return Proof{}, errors.New("provider proof node is not hex")
		}
	}
	return Proof{
		Index:        tsc.Index,
		Nodes:        tsc.Nodes,
		TargetHash:   tsc.Target,
		TargetIsHash: tsc.TargetType == "" || strings.EqualFold(tsc.TargetType, "blockHash") || strings.EqualFold(tsc.TargetType, "hash"),
		Source:       c.name,
	}, nil
}

// decodeProof unwraps the array (WhatsOnChain) or decodes the object
// directly (BananaBlocks, Bitails), per this client's endpoint shape.
func (c *client) decodeProof(body []byte) ([]tscProof, error) {
	if c.proofIsArray {
		var arr []tscProof
		if err := json.Unmarshal(body, &arr); err != nil {
			return nil, fmt.Errorf("decode proof array: %w", err)
		}
		if len(arr) == 0 {
			return nil, fmt.Errorf("provider returned no proof")
		}
		return arr, nil
	}
	var tsc tscProof
	if err := json.Unmarshal(body, &tsc); err != nil {
		return nil, fmt.Errorf("decode proof: %w", err)
	}
	return []tscProof{tsc}, nil
}

// fetchTxInfo gets WhatsOnChain's small /tx/{txid} metadata object through
// the same client, gate and 429 cool-down as its raw/proof/spent requests.
func (c *client) fetchTxInfo(ctx context.Context, base, txid string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.gate.refusal(c.name); err != nil {
		return nil, err
	}
	if base == "" {
		base = c.base
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/tx/"+txid, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if err := c.statusOK(resp); err != nil {
		return nil, err
	}
	return readLimited(resp.Body, maxProviderMetadataBytes)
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

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}

// retryAfter reads a Retry-After header given as seconds or an HTTP date,
// including the provider gate's one-hour cap.
func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(v)
	var hold time.Duration
	if err == nil && n > 0 {
		hold = time.Duration(n) * time.Second
	} else if when, dateErr := http.ParseTime(v); dateErr == nil {
		hold = time.Until(when)
	}
	if hold <= 0 {
		return 0
	}
	if hold > time.Hour {
		return time.Hour
	}
	return hold
}
