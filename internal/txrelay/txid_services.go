package txrelay

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type txIDServiceRequest struct {
	TxHex string `json:"txhex,omitempty"`
	Raw   string `json:"raw,omitempty"`
}

type bitailsResponse struct {
	TxID  string          `json:"txid"`
	Error json.RawMessage `json:"error"`
}

type bananaPendingResponse struct {
	Accepted *bool `json:"accepted"`
}

type providerSubmitError struct {
	kind   string
	status int
	detail string
}

func (e *providerSubmitError) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("%s returned HTTP %d: %s", e.kind, e.status, e.detail)
	}
	return e.kind + ": " + e.detail
}

func (c *ARCClient) submitTxIDService(ctx context.Context, endpoint BroadcasterEndpoint, input submitInput) attemptResult {
	if input.parseErr != nil {
		return failedAttempt(&providerSubmitError{kind: endpoint.Kind, detail: "transaction bytes do not parse"}, "transaction parse error")
	}

	requestBody := txIDServiceRequest{TxHex: hex.EncodeToString(input.standard)}
	path := "/tx/raw"
	headers := map[string]string{}
	switch endpoint.Kind {
	case BroadcasterWhatsOnChain:
		if endpoint.APIKey != "" {
			headers["Authorization"] = endpoint.APIKey
		}
	case BroadcasterBitails:
		path = "/tx/broadcast"
		requestBody = txIDServiceRequest{Raw: hex.EncodeToString(input.standard)}
		if endpoint.APIKey != "" {
			headers["apikey"] = endpoint.APIKey
		}
	case BroadcasterBananaBlocks:
		if endpoint.APIKey != "" {
			headers["Authorization"] = "Bearer " + endpoint.APIKey
		}
	}
	body, err := json.Marshal(requestBody)
	if err != nil {
		return failedAttempt(&providerSubmitError{kind: endpoint.Kind, detail: "could not encode request"}, "request encoding failed")
	}
	httpResult := c.doRequest(ctx, endpoint, http.MethodPost, path, body, "application/json", headers)
	if httpResult.err != nil {
		return attemptResult{err: httpResult.err, reason: httpResult.reason, cooldownReason: httpResult.cooldownReason}
	}

	if endpoint.Kind == BroadcasterBananaBlocks && httpResult.status == http.StatusServiceUnavailable {
		var pending bananaPendingResponse
		if json.Unmarshal(httpResult.body, &pending) == nil && pending.Accepted != nil && !*pending.Accepted {
			return failedAttempt(&providerSubmitError{
				kind: endpoint.Kind, status: httpResult.status, detail: "transaction is pending",
			}, "transaction pending")
		}
	}

	returnedTxID, success := parseTxIDServiceSuccess(endpoint.Kind, httpResult.status, httpResult.body)
	if !success {
		detail := "broadcast was not accepted"
		if httpResult.status >= 200 && httpResult.status < 300 {
			detail = "success response had no valid txid"
		}
		return attemptResult{
			err:    &providerSubmitError{kind: endpoint.Kind, status: httpResult.status, detail: detail},
			reason: fmt.Sprintf("HTTP %d", httpResult.status), cooldownReason: cooldownForStatus(httpResult.status),
		}
	}
	if !strings.EqualFold(returnedTxID, input.txid) {
		return failedAttempt(&providerSubmitError{kind: endpoint.Kind, detail: "response txid does not match submitted transaction"}, "txid mismatch")
	}
	return attemptResult{response: &ARCResponse{TxID: strings.ToLower(returnedTxID), Status: "SEEN_ON_NETWORK"}}
}

func parseTxIDServiceSuccess(kind string, status int, body []byte) (string, bool) {
	switch kind {
	case BroadcasterWhatsOnChain, BroadcasterBananaBlocks:
		if status != http.StatusOK {
			return "", false
		}
		var txid string
		if json.Unmarshal(body, &txid) != nil || txid == "" {
			return "", false
		}
		return txid, true
	case BroadcasterBitails:
		if status < 200 || status >= 300 {
			return "", false
		}
		var response bitailsResponse
		if json.Unmarshal(body, &response) != nil || response.TxID == "" {
			return "", false
		}
		if len(response.Error) != 0 && string(response.Error) != "null" {
			return "", false
		}
		return response.TxID, true
	default:
		return "", false
	}
}
