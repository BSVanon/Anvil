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
// A WhatsOnChain record counts only when it names txid. Like TxStatusContext,
// it never reads the local tx folder or the outside provider list, and it
// logs nothing.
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

func (f *ProofFetcher) wocTxAnswer(ctx context.Context, txid string) TxSourceAnswer {
	answer := TxSourceAnswer{Source: BEEFSourceWoC}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.wocBaseURL+"/tx/"+txid, nil)
	if err != nil {
		answer.Err = fmt.Errorf("WoC tx info request: %w", err)
		return answer
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		answer.Err = fmt.Errorf("WoC tx info request: %w", err)
		return answer
	}
	defer drainAndCloseBody(resp.Body)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		answer.Err = fmt.Errorf("read WoC tx info: %w", err)
		return answer
	}
	if resp.StatusCode == http.StatusNotFound {
		return answer
	}
	if resp.StatusCode != http.StatusOK {
		answer.Err = fmt.Errorf("WoC returned %d", resp.StatusCode)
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
