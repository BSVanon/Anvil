package spv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// TxSourceAnswer is one upstream source's answer about a txid, as
// ProbeTxSources reports it.
type TxSourceAnswer struct {
	Source string // BEEFSourceARC | BEEFSourceWoC
	// Err is set when the source failed, or gave an answer that is neither a
	// record of the txid nor a positive not-found. The other fields then
	// mean nothing.
	Err error
	// Found is false, with Err nil, only on the source's positive not-found:
	// every ARC status endpoint answered HTTP 404, or WhatsOnChain did.
	Found bool
	// Status is ARC's txStatus verbatim. WhatsOnChain has none, so it is
	// synthesized as MINED or SEEN_ON_NETWORK, as in TxStatusContext.
	Status        string
	Mined         bool   // an active-chain confirmation at BlockHeight
	BlockHeight   uint32 // the confirmed height when Mined, else 0
	BlockEvidence bool   // the answer names a block in any way
}

// ProbeTxSources asks every configured status source about txid and reports
// each one's answer, for a caller that must know which sources answered what:
// ARC when it is configured, through its strict status walk, and WhatsOnChain
// always, even when ARC answered. Unlike TxStatusContext, no source's fault is
// swallowed or replaced by another source's answer; it is that source's Err.
// A WhatsOnChain record counts only when it names txid. WhatsOnChain is asked
// through the provider list's WhatsOnChain client when that list is wired
// (wocTxRecord), never any other provider in it. Like TxStatusContext, it
// never reads the local tx folder, and it logs nothing.
func (f *ProofFetcher) ProbeTxSources(ctx context.Context, txid string) []TxSourceAnswer {
	if ctx == nil {
		ctx = context.Background()
	}
	answers := make([]TxSourceAnswer, 0, 2)
	if f.arcClient != nil {
		answers = append(answers, arcTxAnswer(ctx, f.arcClient, txid))
	}
	return append(answers, f.wocTxAnswer(ctx, txid))
}

func arcTxAnswer(ctx context.Context, client *txrelay.ARCClient, txid string) TxSourceAnswer {
	answer := TxSourceAnswer{Source: BEEFSourceARC}
	response, err := client.QueryStatusStrictContext(ctx, txid)
	switch {
	case errors.Is(err, txrelay.ErrStatusNotFound):
		return answer
	case err != nil:
		answer.Err = fmt.Errorf("ARC status: %w", err)
		return answer
	case response == nil:
		answer.Err = errors.New("ARC status gave no answer")
		return answer
	}
	// As in TxStatusContext: only ARC's MINED is an active-chain
	// confirmation; a block hash or height on any status still names a block.
	answer.Found, answer.Status = true, response.Status
	answer.Mined = response.Status == "MINED" && response.BlockHeight > 0
	if answer.Mined {
		answer.BlockHeight = response.BlockHeight
	}
	answer.BlockEvidence = response.BlockHash != "" || response.BlockHeight > 0
	return answer
}

// cooldownWaitKey marks a context whose caller may wait out a short
// WhatsOnChain cool-down; see WithCooldownWait.
type cooldownWaitKey struct{}

// WithCooldownWait marks ctx so that ProbeTxSources, with the provider list
// wired, waits out a short WhatsOnChain 429 hold (one that ends within the
// configured cool-down minimum, at most two minimums in all) and asks again,
// instead of answering with the gate's refusal. Only the wallet reconciler's
// probe sets it. Every other caller, the wallet library's own status and
// merkle-path calls among them, keeps the immediate fault and the 30 second
// bound on the whole call.
func WithCooldownWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, cooldownWaitKey{}, true)
}

// CooldownWaitAllowed reports whether ctx carries WithCooldownWait's mark.
func CooldownWaitAllowed(ctx context.Context) bool {
	allowed, _ := ctx.Value(cooldownWaitKey{}).(bool)
	return allowed
}

func (f *ProofFetcher) wocTxAnswer(ctx context.Context, txid string) TxSourceAnswer {
	answer := TxSourceAnswer{Source: BEEFSourceWoC}
	// The waiting fetch bounds each request to 30 seconds itself, outside its
	// waits; every other call keeps the bound on the whole call.
	wait := f.providers != nil && CooldownWaitAllowed(ctx)
	requestCtx, cancel := ctx, func() {}
	if !wait {
		requestCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
	}
	body, found, err := f.wocTxRecord(requestCtx, txid, wait)
	cancel()
	if err != nil {
		answer.Err = err
		return answer
	}
	if !found {
		return answer
	}
	var info struct {
		TxID          string `json:"txid"`
		BlockHeight   int64  `json:"blockheight"`
		BlockHash     string `json:"blockhash"`
		Confirmations int64  `json:"confirmations"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		answer.Err = fmt.Errorf("parse WoC tx info: %w", err)
		return answer
	}
	if !strings.EqualFold(info.TxID, txid) {
		answer.Err = errors.New("WoC tx info does not name the queried transaction")
		return answer
	}
	answer.Found = true
	answer.BlockEvidence = info.BlockHash != "" || info.Confirmations > 0 || info.BlockHeight > int64(^uint32(0))
	// A record with no height in uint32 range is in the mempool.
	answer.Mined = info.BlockHeight > 0 && info.BlockHeight <= int64(^uint32(0))
	if answer.Mined {
		answer.BlockHeight = uint32(info.BlockHeight)
	}
	answer.Status = syntheticStatus(answer.Mined)
	return answer
}

// wocTxInfoLimit caps WhatsOnChain's /tx/{txid} reply, as the provider list's
// metadata cap does. A larger reply is a fault, never a truncated record.
const wocTxInfoLimit = 1 << 20

// wocTxRecord gets WhatsOnChain's /tx/{txid} reply. found is false with a nil
// error only on WhatsOnChain's own HTTP 404. With the shared provider list
// wired, as on every node, it goes through that list's WhatsOnChain client:
// the same gate, 429 hold and API key as every other WhatsOnChain fetch, as
// fetchBlockHeight does. A gate hold, a 429, no WhatsOnChain client in the
// list, or a reply over wocTxInfoLimit is a fault, never a not-found. With
// wait set, a short 429 hold is waited out first (WithCooldownWait).
func (f *ProofFetcher) wocTxRecord(ctx context.Context, txid string, wait bool) ([]byte, bool, error) {
	if f.providers != nil {
		base := ""
		if f.wocBaseSet {
			base = f.wocBaseURL
		}
		var body []byte
		var err error
		if wait {
			body, err = f.providers.FetchWhatsOnChainTxInfoWaitingCooldown(ctx, txid, base, 30*time.Second)
		} else {
			body, err = f.providers.FetchWhatsOnChainTxInfo(ctx, txid, base)
		}
		switch {
		case txsource.IsNotFound(err):
			return nil, false, nil
		case err != nil:
			return nil, false, fmt.Errorf("WoC tx info request: %w", err)
		}
		return body, true, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.wocBaseURL+"/tx/"+txid, nil)
	if err != nil {
		return nil, false, fmt.Errorf("WoC tx info request: %w", err)
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("WoC tx info request: %w", err)
	}
	defer drainAndCloseBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("WoC returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, wocTxInfoLimit+1))
	if err != nil {
		return nil, false, fmt.Errorf("read WoC tx info: %w", err)
	}
	if len(body) > wocTxInfoLimit {
		return nil, false, fmt.Errorf("WoC tx info exceeds %d bytes", wocTxInfoLimit)
	}
	return body, true, nil
}
