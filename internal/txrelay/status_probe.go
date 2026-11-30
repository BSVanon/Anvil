package txrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"time"
)

const statusProbeTimeout = 5 * time.Second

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
	probeCtx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	defer cancel()

	for _, endpoint := range c.endpoints {
		if probeCtx.Err() != nil {
			return nil
		}
		result := c.queryEndpoint(probeCtx, endpoint, txid)
		if known := convertedStatus(txid, result.response); known != nil {
			return known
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

func convertedStatus(txid string, response *ARCResponse) *ARCResponse {
	if response == nil || response.TxID != txid {
		return nil
	}
	if response.Status != "SEEN_ON_NETWORK" &&
		(response.Status != "MINED" || response.BlockHeight == 0) {
		return nil
	}
	known := *response
	known.TxID = txid
	known.AlreadyKnown = true
	return &known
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
