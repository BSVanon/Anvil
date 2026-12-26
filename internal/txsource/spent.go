package txsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// SpentStatus asks provider name, now, whether txid:vout is spent, through
// that provider's existing client and gate: the same gate FetchRawTx and
// FetchProof use for it (pacing, 429 cool-down, Bitails' daily cap), so a
// spent-status call counts against the same process-wide budget as every
// other call to that provider. It never waits. A gate that refuses right
// now gives a *GateRefusal before any request is made; ctx ending gives
// ctx's error; every other failure is a plain error: a name not in this
// Providers' order, a transport error, a non-200 status (a 429 also starts
// the gate's cool-down), or a reply that does not parse, does not echo
// the outpoint asked about, or does not name a usable spender.
//
// A "spent" answer is only the provider's claim. Nothing in this package
// checks that spendingTxid exists or spends txid:vout; internal/spendwatch
// verifies it before acting on it. confirmed is true only for a spend
// WhatsOnChain reports as mined (see ParseWhatsOnChainSpent); a
// BananaBlocks spend is never reported confirmed (see bananaBlocksSpend).
func (p *Providers) SpentStatus(ctx context.Context, name, txid string, vout uint32) (spent bool, spendingTxid string, confirmed bool, err error) {
	if p == nil {
		return false, "", false, ErrMiss
	}
	if !ValidTxid(txid) {
		return false, "", false, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	for _, c := range p.clients {
		if c.name == name && c.spentPath != nil {
			return c.spentStatus(ctx, txid, vout)
		}
	}
	return false, "", false, fmt.Errorf("%w: provider %q is not configured", ErrMiss, name)
}

// CanNameSpend reports whether provider name's spent-status reply can ever
// name a spending transaction: true for WhatsOnChain and BananaBlocks;
// false for Bitails, whose endpoint only ever confirms "unspent" (see
// bitailsOutputStatus), and for a name this package does not know.
func CanNameSpend(name string) bool {
	ep, ok := endpoints[name]
	return ok && ep.namesSpend
}

// CooldownHold reports provider name's 429 hold running now, nil when none
// is (or name is not configured), and its configured minimum cool-down. It
// only reads the gate: it reserves and spends no request slot.
func (p *Providers) CooldownHold(name string) (*GateRefusal, time.Duration) {
	if p == nil {
		return nil, 0
	}
	for _, c := range p.clients {
		if c.name == name {
			return c.gate.cooldownRefusal(c.name, time.Now()), c.gate.cooldownMinimum()
		}
	}
	return nil, 0
}

// spentStatus gets and parses txid:vout's spent status through the same gate
// as raw transaction and proof fetches. A paced gate is refused immediately;
// callers coordinate any bounded re-probe with WaitForPacedProviders.
func (c *client) spentStatus(ctx context.Context, txid string, vout uint32) (bool, string, bool, error) {
	err := ctx.Err()
	if err == nil {
		err = c.gate.refusal(c.name)
	}
	if err != nil {
		return false, "", false, err
	}
	req, err := c.newRequest(ctx, c.spentPath(c.base, txid, vout))
	if err != nil {
		return false, "", false, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, "", false, err
	}
	defer drainAndClose(resp.Body)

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
	return c.decodeSpent(body, txid, vout)
}

// decodeSpent parses body per this client's provider, for a request about
// txid:vout. Every parser is strict: a reply missing a field it needs, or
// naming a different outpoint than the one asked about, is an error (the
// caller asks its next provider), never read as "unspent".
func (c *client) decodeSpent(body []byte, txid string, vout uint32) (bool, string, bool, error) {
	switch c.name {
	case WhatsOnChain:
		spender, confirmed, err := ParseWhatsOnChainSpent(body)
		if err != nil {
			return false, "", false, err
		}
		return true, spender, confirmed, nil
	case BananaBlocks:
		return decodeBananaBlocksSpend(body, txid, vout)
	case Bitails:
		return decodeBitailsStatus(body, txid, vout)
	default:
		return false, "", false, fmt.Errorf("spent status is not configured for %s", c.name)
	}
}

// whatsOnChainSpent is WhatsOnChain's GET /tx/{txid}/{vout}/spent 200
// body: the spending input's txid and vin, and a status that is
// "confirmed" once the spending transaction itself is mined.
type whatsOnChainSpent struct {
	TxID   string `json:"txid"`
	Vin    int    `json:"vin"`
	Status string `json:"status"`
}

// ParseWhatsOnChainSpent parses WhatsOnChain's GET /tx/{txid}/{vout}/spent
// 200 body, {"txid":"<spending txid>","vin":<input index>,"status":
// "confirmed"} (an unspent output answers 404 instead, which a caller
// handles before this): the spending txid, lowercased, and whether
// WhatsOnChain reports the spending transaction as confirmed. The reply
// names only the spender, never the outpoint asked about, so it carries
// nothing to check against the request. This is the one parser for that
// reply: this package's WhatsOnChain client and internal/spendwatch's
// built-in one both use it.
func ParseWhatsOnChainSpent(body []byte) (spendingTxid string, confirmed bool, err error) {
	var r whatsOnChainSpent
	if err := json.Unmarshal(body, &r); err != nil {
		return "", false, fmt.Errorf("decode spent reply: %w", err)
	}
	spender := strings.ToLower(r.TxID)
	if !ValidTxid(spender) {
		return "", false, errors.New("spent reply names no valid txid")
	}
	return spender, r.Status == "confirmed", nil
}

// bananaBlocksSpend is BananaBlocks' GET .../txo/{txid}/{vout}/spend 200
// body. Confirmed live 2026-11-26 against both a spent and an unspent
// mainnet outpoint (testdata/bananablocks_spend_*.json): both echo the
// outpoint as txid and vout, and both carry spent. A reply without spent,
// or for another outpoint, is refused. spendScope's meaning is not
// documented (the spent fixture says "confirmed" for a spend eight blocks
// deep), so it is not relied on: a BananaBlocks spend is never reported
// as confirmed, and so is cached only for the unspent TTL, never for good.
type bananaBlocksSpend struct {
	Txid      string  `json:"txid"`
	Vout      *uint32 `json:"vout"`
	Spent     *bool   `json:"spent"`
	SpentTxid string  `json:"spentTxid"`
}

func decodeBananaBlocksSpend(body []byte, txid string, vout uint32) (bool, string, bool, error) {
	var r bananaBlocksSpend
	if err := json.Unmarshal(body, &r); err != nil {
		return false, "", false, fmt.Errorf("decode spend status: %w", err)
	}
	if r.Spent == nil {
		return false, "", false, errors.New("spend status has no spent field")
	}
	if !strings.EqualFold(r.Txid, txid) || r.Vout == nil || *r.Vout != vout {
		return false, "", false, errors.New("spend status names a different outpoint")
	}
	if !*r.Spent {
		if r.SpentTxid != "" {
			return false, "", false, errors.New("spend status says unspent but names a spender")
		}
		return false, "", false, nil
	}
	spender := strings.ToLower(r.SpentTxid)
	if !ValidTxid(spender) {
		return false, "", false, errors.New("provider reported spent without a usable spending txid")
	}
	return true, spender, false, nil
}

// bitailsOutputStatus is Bitails' GET .../tx/{txid}/output/{i}/status 200
// body. Confirmed live 2026-11-26 — see testdata/bitails_status_*.json.
// Bitails' own reply carries a deprecation notice ("The outputs spentIn
// are no longer available"): a spent output and a nonexistent one both
// answer status":"unknown" with no spent field at all, so this endpoint,
// as deployed today, can confirm "unspent" (status":"exists", spent:false)
// but never supplies a spending txid (CanNameSpend is false for it). Both
// fixtures echo the outpoint as txid and index; a reply for another
// outpoint is refused.
type bitailsOutputStatus struct {
	Txid   string  `json:"txid"`
	Index  *uint32 `json:"index"`
	Status string  `json:"status"`
	Spent  *bool   `json:"spent"`
}

func decodeBitailsStatus(body []byte, txid string, vout uint32) (bool, string, bool, error) {
	var r bitailsOutputStatus
	if err := json.Unmarshal(body, &r); err != nil {
		return false, "", false, fmt.Errorf("decode output status: %w", err)
	}
	if !strings.EqualFold(r.Txid, txid) || r.Index == nil || *r.Index != vout {
		return false, "", false, errors.New("output status names a different outpoint")
	}
	if r.Status == "exists" && r.Spent != nil && !*r.Spent {
		return false, "", false, nil
	}
	if r.Status == "unknown" && r.Spent == nil {
		return false, "", false, errCannotConfirm
	}
	return false, "", false, errUnusableStatus
}

// errCannotConfirm is Bitails' documented status reply that confirms neither
// unspent nor a spend: status "unknown" with no spent field, which a spent
// output and a nonexistent one both give. errUnusableStatus, with the same
// text, is any other reply for the outpoint that confirms nothing: an
// ordinary failure, never set aside as "cannot confirm".
var (
	errCannotConfirm  = errors.New("provider's output status does not usably confirm either way")
	errUnusableStatus = errors.New("provider's output status does not usably confirm either way")
)

// CannotConfirm reports whether err is a provider's reply that confirms
// neither unspent nor a spend (Bitails' "unknown"), not a failure to answer.
func CannotConfirm(err error) bool { return errors.Is(err, errCannotConfirm) }
