package txrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	statusProbeTimeout       = 5 * time.Second
	maxConcurrentStatusProbe = 4
	statusProbeCacheTTL      = 2 * time.Second
	statusProbeCacheCapacity = 4096
)

// statusProbeSlots is process-wide. Coordinators keep each client's cache and
// single-flight local, while every client shares this upstream concurrency cap.
var statusProbeSlots = make(chan struct{}, maxConcurrentStatusProbe)

type duplicateSubmitError struct{ kind string }

func (e *duplicateSubmitError) Error() string {
	return fmt.Sprintf("%s reports the transaction already known without txid-bound acceptance", e.kind)
}

// IsDuplicateSubmit reports an already-known answer that is not acceptance by
// itself. Missing-or-spent inputs and double-spend attempts are ambiguous
// competing-spend answers, not proof that this exact transaction is a replay.
func IsDuplicateSubmit(response *ARCResponse, err error) bool {
	var duplicate *duplicateSubmitError
	if errors.As(err, &duplicate) {
		return true
	}
	return response != nil && response.AlreadyKnown
}

// IsMissingInputsSubmit reports ARC's ambiguous 462 answer. The submitted
// transaction, a competitor, or a missing parent may account for the inputs.
func IsMissingInputsSubmit(err error) bool {
	var httpErr *ARCHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == 462
}

// IsDoubleSpendAttempt reports ARC's non-final competing-spend status.
func IsDoubleSpendAttempt(response *ARCResponse) bool {
	return response != nil && response.Status == "DOUBLE_SPEND_ATTEMPTED"
}

type statusProbeCall struct {
	done     chan struct{}
	response *ARCResponse
}

type statusProbeCacheEntry struct {
	response *ARCResponse
	expires  time.Time
}

type statusProbeCoordinator struct {
	mu       sync.Mutex
	inFlight map[string]*statusProbeCall
	cache    map[string]statusProbeCacheEntry
}

func newStatusProbeCoordinator() *statusProbeCoordinator {
	return &statusProbeCoordinator{
		inFlight: make(map[string]*statusProbeCall),
		cache:    make(map[string]statusProbeCacheEntry),
	}
}

// SubmitOptions controls optional behavior without changing payment submits.
type SubmitOptions struct {
	ResolveDuplicates bool
}

// StatusInfoFetcher returns a transaction metadata body from an independent
// chain source. It is wired once during startup and shares that source's gate.
type StatusInfoFetcher func(context.Context, string) ([]byte, error)

// SetStatusInfoFetcher supplies the final source used by duplicate resolution.
func (c *ARCClient) SetStatusInfoFetcher(fetch StatusInfoFetcher) {
	if c != nil {
		c.statusInfo = fetch
	}
}

// SubmitContextWithOptions is SubmitContext with explicitly opted-in behavior.
func (c *ARCClient) SubmitContextWithOptions(ctx context.Context, raw []byte, options SubmitOptions) (*ARCResponse, error) {
	return c.submitContext(ctx, raw, options)
}

func isExtendedFormat(raw []byte) bool {
	return len(raw) >= 10 && bytes.Equal(raw[4:10], []byte{0, 0, 0, 0, 0, 0xef})
}

func shouldProbeResponse(response *ARCResponse) bool {
	return response != nil && (response.AlreadyKnown ||
		(response.Status != "SEEN_ON_NETWORK" && response.Status != "MINED"))
}

func (c *ARCClient) resolveDuplicate(ctx context.Context, txid string) *ARCResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	canonical, err := normalizeTxID(txid)
	if err != nil {
		return nil
	}
	return c.probes.do(ctx, canonical, func(runCtx context.Context) *ARCResponse {
		probeCtx, cancel := context.WithTimeout(runCtx, statusProbeTimeout)
		defer cancel()
		return c.probeStatus(probeCtx, canonical)
	})
}

// ProbeStatusContext returns only an exact-txid network verdict. A nil answer
// means the bounded shared probe could not confirm one.
func (c *ARCClient) ProbeStatusContext(ctx context.Context, txid string) *ARCResponse {
	if c == nil {
		return nil
	}
	return c.resolveDuplicate(ctx, txid)
}

func (c *ARCClient) probeStatus(probeCtx context.Context, txid string) *ARCResponse {
	for _, index := range c.probeIndices() {
		if probeCtx.Err() != nil {
			return nil
		}
		endpoint := c.endpoints[index]
		result := c.queryEndpoint(probeCtx, endpoint, txid)
		if result.cooldownReason != "" {
			c.startCooldown(index, endpoint, result.cooldownReason)
		}
		if verdict := convertedStatus(txid, result.response); verdict != nil {
			return verdict
		}
	}
	if c.statusInfo == nil || probeCtx.Err() != nil {
		return nil
	}
	body, err := c.statusInfo(probeCtx, txid)
	if err != nil {
		return nil
	}
	return convertedInfo(txid, body)
}

func (c *ARCClient) probeIndices() []int {
	now := time.Now()
	indices := make([]int, 0, len(c.endpoints))
	c.cooldownMu.Lock()
	defer c.cooldownMu.Unlock()
	for i, endpoint := range c.endpoints {
		if endpoint.Kind != BroadcasterARC && endpoint.Kind != BroadcasterBSVBroadcaster {
			continue
		}
		if !c.cooldowns[i].After(now) {
			indices = append(indices, i)
		}
	}
	return indices
}

func convertedStatus(txid string, response *ARCResponse) *ARCResponse {
	if response == nil || response.TxID != txid {
		return nil
	}
	positive := response.Status == "SEEN_ON_NETWORK" ||
		(response.Status == "MINED" && response.BlockHeight > 0)
	if !positive && response.Status != "REJECTED" {
		return nil
	}
	known := *response
	known.TxID = txid
	known.AlreadyKnown = positive
	return &known
}

func resolvedBroadcastResponse(original, probe *ARCResponse) *ARCResponse {
	if probe == nil {
		return nil
	}
	if probe.Status == "SEEN_ON_NETWORK" || (probe.Status == "MINED" && probe.BlockHeight > 0) {
		return probe
	}
	if original != nil && knownARCStatus(original.Status) && !arcStatusHoldsOnNetwork(original.Status) && probe.Status == "REJECTED" {
		return probe
	}
	return nil
}

func convertedInfo(txid string, body []byte) *ARCResponse {
	var info struct {
		TxID        string `json:"txid"`
		Hash        string `json:"hash"`
		BlockHash   string `json:"blockhash"`
		BlockHeight uint32 `json:"blockheight"`
	}
	if json.Unmarshal(body, &info) != nil || info.BlockHeight == 0 {
		return nil
	}
	bound := info.TxID
	if bound == "" {
		bound = info.Hash
	}
	canonical, err := normalizeTxID(bound)
	if err != nil || canonical != txid {
		return nil
	}
	if info.TxID != "" && info.Hash != "" {
		hash, err := normalizeTxID(info.Hash)
		if err != nil || hash != txid {
			return nil
		}
	}
	return &ARCResponse{
		TxID: txid, Status: "MINED", BlockHash: info.BlockHash,
		BlockHeight: info.BlockHeight, AlreadyKnown: true,
	}
}

func (p *statusProbeCoordinator) do(ctx context.Context, txid string, run func(context.Context) *ARCResponse) *ARCResponse {
	now := time.Now()
	p.mu.Lock()
	if cached, ok := p.cache[txid]; ok && cached.expires.After(now) {
		response := cloneARCResponse(cached.response)
		p.mu.Unlock()
		return response
	}
	delete(p.cache, txid)
	if call := p.inFlight[txid]; call != nil {
		p.mu.Unlock()
		select {
		case <-call.done:
			return cloneARCResponse(call.response)
		case <-ctx.Done():
			return nil
		}
	}
	call := &statusProbeCall{done: make(chan struct{})}
	p.inFlight[txid] = call
	p.mu.Unlock()

	select {
	case statusProbeSlots <- struct{}{}:
		call.response = run(ctx)
		<-statusProbeSlots
	case <-ctx.Done():
	}

	p.mu.Lock()
	delete(p.inFlight, txid)
	if ctx.Err() == nil {
		p.makeCacheRoom(now)
		p.cache[txid] = statusProbeCacheEntry{
			response: cloneARCResponse(call.response), expires: time.Now().Add(statusProbeCacheTTL),
		}
	}
	close(call.done)
	response := cloneARCResponse(call.response)
	p.mu.Unlock()
	return response
}

func (p *statusProbeCoordinator) makeCacheRoom(now time.Time) {
	if len(p.cache) < statusProbeCacheCapacity {
		return
	}
	var oldestKey string
	var oldest time.Time
	for txid, entry := range p.cache {
		if !entry.expires.After(now) {
			delete(p.cache, txid)
			continue
		}
		if oldestKey == "" || entry.expires.Before(oldest) {
			oldestKey, oldest = txid, entry.expires
		}
	}
	if len(p.cache) >= statusProbeCacheCapacity {
		delete(p.cache, oldestKey)
	}
}

func cloneARCResponse(response *ARCResponse) *ARCResponse {
	if response == nil {
		return nil
	}
	copyOf := *response
	return &copyOf
}
