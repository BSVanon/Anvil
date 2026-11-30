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
	RawTx string `json:"rawtx,omitempty"`
}

type bitailsResponse struct {
	TxID  string          `json:"txid"`
	Error json.RawMessage `json:"error"`
}

type bananaBlocksResponse struct {
	TxID     string          `json:"txid"`
	TxStatus string          `json:"txStatus"`
	Accepted *bool           `json:"accepted"`
	Error    string          `json:"error"`
	Status   json.RawMessage `json:"status"`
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

func (e *providerSubmitError) HTTPStatus() int { return e.status }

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
		path = "/tx/broadcast"
		requestBody = txIDServiceRequest{RawTx: hex.EncodeToString(input.standard)}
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

	if endpoint.Kind == BroadcasterWhatsOnChain && httpResult.status != http.StatusOK &&
		(whatsOnChainAlreadyKnown(httpResult.body) || widenedAlreadyKnown(httpResult.body)) {
		return duplicateServiceResult(endpoint.Kind, input, duplicateResponseTxID(httpResult.body))
	}

	if endpoint.Kind == BroadcasterBananaBlocks {
		return c.submitBananaBlocks(input, httpResult)
	}
	if endpoint.Kind == BroadcasterBitails {
		return c.submitBitails(input, httpResult)
	}
	returnedTxID, success := parseTxIDServiceSuccess(endpoint.Kind, httpResult.status, httpResult.body)
	if !success {
		return txIDServiceFailure(c, endpoint.Kind, httpResult.status, httpResult.body, "broadcast was not accepted")
	}
	if !strings.EqualFold(returnedTxID, input.txid) {
		return txIDServiceFailure(c, endpoint.Kind, httpResult.status, httpResult.body, "response txid does not match submitted transaction")
	}
	return attemptResult{response: &ARCResponse{TxID: strings.ToLower(returnedTxID), Status: "SEEN_ON_NETWORK"}}
}

func (c *ARCClient) submitBananaBlocks(input submitInput, result httpAttempt) attemptResult {
	if result.status != http.StatusOK {
		return txIDServiceFailure(c, BroadcasterBananaBlocks, result.status, result.body, "broadcast was not accepted")
	}
	var response bananaBlocksResponse
	if err := json.Unmarshal(result.body, &response); err != nil {
		return txIDServiceFailure(c, BroadcasterBananaBlocks, result.status, result.body, "invalid response")
	}
	bound := strings.EqualFold(response.TxID, input.txid)
	// This is the same bound REJECTED response path as ARC: SubmitContext
	// returns it immediately, letting the payment layer classify the refusal.
	if bound && response.TxStatus == "REJECTED" {
		return attemptResult{response: &ARCResponse{TxID: input.txid, Status: "REJECTED"}}
	}
	if response.Accepted != nil && *response.Accepted && bound &&
		(response.TxStatus == "SEEN_ON_NETWORK" || response.TxStatus == "MINED") {
		return attemptResult{response: &ARCResponse{TxID: input.txid, Status: response.TxStatus}}
	}
	failure := txIDServiceFailure(c, BroadcasterBananaBlocks, result.status, result.body, "broadcast was not accepted")
	if response.Accepted != nil && *response.Accepted && bound && response.TxStatus != "" {
		failure.boundResponse = &ARCResponse{TxID: input.txid, Status: response.TxStatus}
	}
	return failure
}

func (c *ARCClient) submitBitails(input submitInput, result httpAttempt) attemptResult {
	if result.status < 200 || result.status >= 300 {
		return txIDServiceFailure(c, BroadcasterBitails, result.status, result.body, "broadcast was not accepted")
	}
	var response bitailsResponse
	if err := json.Unmarshal(result.body, &response); err != nil {
		return txIDServiceFailure(c, BroadcasterBitails, result.status, result.body, "invalid response")
	}
	if bitailsErrorCode(response.Error) == "-27" {
		if response.TxID != "" && !strings.EqualFold(response.TxID, input.txid) {
			return txIDServiceFailure(c, BroadcasterBitails, result.status, result.body, "response txid does not match submitted transaction")
		}
		return duplicateServiceResult(BroadcasterBitails, input, response.TxID)
	}
	if len(response.Error) != 0 && string(response.Error) != "null" {
		return txIDServiceFailure(c, BroadcasterBitails, result.status, result.body, "broadcast was not accepted")
	}
	if response.TxID == "" {
		return txIDServiceFailure(c, BroadcasterBitails, result.status, result.body, "success response had no valid txid")
	}
	if !strings.EqualFold(response.TxID, input.txid) {
		return txIDServiceFailure(c, BroadcasterBitails, result.status, result.body, "response txid does not match submitted transaction")
	}
	return attemptResult{response: &ARCResponse{TxID: input.txid, Status: "SEEN_ON_NETWORK"}}
}

func duplicateServiceResult(kind string, input submitInput, returnedTxID string) attemptResult {
	bound := false
	if canonical, err := normalizeTxID(returnedTxID); err == nil {
		bound = canonical == input.txid
	}
	if bound {
		return attemptResult{response: &ARCResponse{
			TxID: input.txid, Status: "SEEN_ON_NETWORK", AlreadyKnown: true,
		}}
	}
	return attemptResult{
		err: &duplicateSubmitError{kind: kind}, reason: "already known without acceptance",
		duplicate: true,
	}
}

func duplicateResponseTxID(body []byte) string {
	var response struct {
		TxID string `json:"txid"`
	}
	if json.Unmarshal(body, &response) != nil {
		return ""
	}
	return response.TxID
}

func bitailsErrorCode(raw json.RawMessage) string {
	var value struct {
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	var number json.Number
	if json.Unmarshal(value.Code, &number) == nil {
		return number.String()
	}
	var text string
	if json.Unmarshal(value.Code, &text) == nil {
		return text
	}
	return ""
}

func whatsOnChainAlreadyKnown(body []byte) bool {
	text := strings.ToLower(string(body))
	return strings.Contains(text, "already in mempool") ||
		strings.Contains(text, "already in the mempool") ||
		strings.Contains(text, "txn-already-known")
}

func widenedAlreadyKnown(body []byte) bool {
	text := strings.ToLower(string(body))
	if strings.Contains(text, "missing inputs") || strings.Contains(text, "missing-inputs") ||
		strings.Contains(text, "mempool conflict") || strings.Contains(text, "mempool-conflict") {
		return false
	}
	if strings.Contains(text, "txn-already-in-mempool") {
		return true
	}
	var response struct {
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(body, &response) != nil {
		return false
	}
	return string(response.Code) == "257" || string(response.Code) == `"257"`
}

func txIDServiceFailure(c *ARCClient, kind string, status int, body []byte, detail string) attemptResult {
	if status >= 200 && status < 300 && detail == "broadcast was not accepted" {
		detail = "success response had no valid txid"
	}
	if excerpt := c.sanitizeRemoteText(body); excerpt != "" {
		detail += ": " + excerpt
	}
	return attemptResult{
		err: &providerSubmitError{kind: kind, status: status, detail: detail}, reason: fmt.Sprintf("HTTP %d", status),
		cooldownReason: cooldownForStatus(status),
	}
}

func parseTxIDServiceSuccess(kind string, status int, body []byte) (string, bool) {
	switch kind {
	case BroadcasterWhatsOnChain:
		if status != http.StatusOK {
			return "", false
		}
		var txid string
		if json.Unmarshal(body, &txid) != nil || txid == "" {
			return "", false
		}
		return txid, true
	default:
		return "", false
	}
}
