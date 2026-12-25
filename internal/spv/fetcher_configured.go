package spv

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// ErrNoStatusSource is a configured-only fetcher with no status source for a
// lookup that needs one: no provider list, or, for TxStatus, no WhatsOnChain
// client in it after ARC.
var ErrNoStatusSource = errors.New("spv: no configured status source")

// SetConfiguredSourcesOnly limits this fetcher to ARC (when it has a client)
// and the provider list at their configured URLs. TxStatus asks ARC, then the
// provider list's WhatsOnChain client, and FetchBEEF needs a provider list;
// without them both answer ErrNoStatusSource and send nothing, so no lookup
// falls back to the public WhatsOnChain default. Pair it with
// txsource.NewConfiguredProviders, which builds no WhatsOnChain client when
// whatsonchain is not in the order.
func (f *ProofFetcher) SetConfiguredSourcesOnly() {
	f.configuredOnly = true
}

// configuredSourcesMissing reports a configured-only fetcher whose raw and
// proof lookups would otherwise fall back to the public WhatsOnChain paths.
func (f *ProofFetcher) configuredSourcesMissing() bool {
	return f.configuredOnly && f.providers == nil
}

// txStatusFromConfigured is txStatusFromWoC through the provider list's
// configured WhatsOnChain client and gate.
func (f *ProofFetcher) txStatusFromConfigured(ctx context.Context, txid string) (*TxStatusResult, error) {
	if !f.providers.HasTxInfo() {
		return nil, ErrNoStatusSource
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body, err := f.providers.FetchWhatsOnChainTxInfo(ctx, txid, "")
	if txsource.IsNotFound(err) {
		return &TxStatusResult{Found: false}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("WoC tx info request: %w", err)
	}
	return parseWoCTxStatus(body)
}

// OriginalStatus is the verdict of (*ProofFetcher).OriginalStatus.
type OriginalStatus int

const (
	// StatusUnavailable: no status-capable source is configured, or none
	// answered cleanly for the txid.
	StatusUnavailable OriginalStatus = iota
	// StatusClean: at least one source gave a clean txid-bound answer (a
	// broadcaster's 200 with a recognized non-mined status, or the tx-info
	// source's record or not-found) and no answer indicated mined. A
	// broadcaster's 404 is no answer.
	StatusClean
	// StatusMinedReported: an answer not about another txid indicated mined
	// in any form (txrelay.ReadStatusReply), in this check or, with
	// RecordMinedSightings, in any status answer this fetcher saw.
	StatusMinedReported
)

// OriginalStatus asks every configured status-capable source about txid,
// needing no raw bytes: each ARC endpoint of kind arc or bsv-broadcaster
// (one request each), and the provider list's WhatsOnChain client at its
// configured URL when the list has one. It never asks a public default. A
// broadcaster's 404 is no answer: it answers 404 for any transaction it was
// never given. Every answer is read by txrelay.ReadStatusReply; one mined
// indication anywhere, here or among the fetcher's recorded sightings, is
// StatusMinedReported whatever any other answer says. A report is a veto
// only; nothing settles on it.
func (f *ProofFetcher) OriginalStatus(ctx context.Context, txid string) OriginalStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	mined, clean := false, false
	if f.arcClient != nil {
		for _, answer := range f.arcClient.QueryStatusEachContext(ctx, txid) {
			mined = mined || answer.Mined
			clean = clean || answer.Clean
		}
	}
	if f.providers.HasTxInfo() {
		requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		body, err := f.providers.FetchWhatsOnChainTxInfo(requestCtx, txid, "")
		cancel()
		switch {
		case txsource.IsNotFound(err):
			clean = true
		case err == nil:
			reply := txrelay.ReadStatusReply(body, txid)
			mined = mined || reply.Mined
			clean = clean || (reply.Bound && !reply.Mined)
		}
	}
	switch {
	case mined || f.sightings.seen(txid):
		return StatusMinedReported
	case clean:
		return StatusClean
	}
	return StatusUnavailable
}

// RecordMinedSightings makes this fetcher remember, for its whole life, each
// txid that any status-capable answer reported mined: every reply to its ARC
// client's status queries (the proof lookups' walk and every retry
// included) and every tx-info record its provider list returns. OriginalStatus
// then refuses on any of them, even when a later answer says not mined,
// errors or times out. Call it once, after SetProviders and before any
// lookup. Offline recovery builds one fetcher per attempt, so nothing
// carries to the next attempt.
func (f *ProofFetcher) RecordMinedSightings() {
	f.sightings = &minedSightings{txids: map[string]bool{}}
	f.arcClient.SetStatusObserver(f.sightings.observe)
	f.providers.SetTxInfoObserver(f.sightings.observe)
}

// minedSightings is the set of txids a status answer reported mined. A
// sighting is never cleared.
type minedSightings struct {
	mu    sync.Mutex
	txids map[string]bool
}

func (s *minedSightings) observe(txid string, body []byte) {
	if !txrelay.ReadStatusReply(body, txid).Mined {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txids[strings.ToLower(txid)] = true
}

func (s *minedSightings) seen(txid string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txids[strings.ToLower(txid)]
}
