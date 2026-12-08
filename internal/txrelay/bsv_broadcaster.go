package txrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type bsvSubmitResponse struct {
	TxID     string `json:"txid"`
	Status   int    `json:"status"`
	TxStatus string `json:"txStatus"`
}

type bsvTransactionStatus struct {
	TxID        string `json:"txid"`
	TxStatus    string `json:"txStatus"`
	BlockHash   string `json:"blockHash"`
	BlockHeight uint32 `json:"blockHeight"`
	MerklePath  string `json:"merklePath"`
	ExtraInfo   string `json:"extraInfo"`
}

type bsvValidationError struct {
	Status int    `json:"status"`
	TxID   string `json:"txid"`
}

func (c *ARCClient) submitBSVBroadcaster(ctx context.Context, endpoint BroadcasterEndpoint, input submitInput) attemptResult {
	headers := map[string]string{}
	if endpoint.APIKey != "" {
		headers["Authorization"] = "Bearer " + endpoint.APIKey
	}
	httpResult := c.doRequest(ctx, endpoint, http.MethodPost, "/tx", input.wire, "application/octet-stream", headers)
	if httpResult.err != nil {
		return attemptResult{err: httpResult.err, reason: httpResult.reason, cooldownReason: httpResult.cooldownReason}
	}
	if httpResult.status == http.StatusBadRequest {
		status := http.StatusBadRequest
		var validation bsvValidationError
		if json.Unmarshal(httpResult.body, &validation) == nil && validation.Status >= 460 && validation.Status <= 476 {
			if responseTxID, err := normalizeTxID(validation.TxID); err == nil && responseTxID == input.txid {
				status = validation.Status
			}
		}
		return attemptResult{
			err:    &ARCHTTPError{StatusCode: status, Body: c.sanitizeRemoteText(httpResult.body)},
			reason: fmt.Sprintf("HTTP %d", status),
		}
	}
	if httpResult.status != http.StatusAccepted {
		return attemptResult{
			err:    &ARCHTTPError{StatusCode: httpResult.status, Body: c.sanitizeRemoteText(httpResult.body)},
			reason: fmt.Sprintf("HTTP %d", httpResult.status), cooldownReason: cooldownForStatus(httpResult.status),
		}
	}

	var submitted bsvSubmitResponse
	if err := json.Unmarshal(httpResult.body, &submitted); err != nil {
		return failedAttempt(fmt.Errorf("parse BSV Broadcaster response: %w", err), "invalid response")
	}
	responseTxID, err := normalizeTxID(submitted.TxID)
	if err != nil {
		return failedAttempt(errors.New("BSV Broadcaster response has no valid txid"), "invalid txid")
	}
	response := &ARCResponse{TxID: responseTxID, Status: mapBSVStatus(c.sanitizeRemoteText([]byte(submitted.TxStatus)), "")}
	if response.TxID != input.txid {
		return failedAttempt(errors.New("BSV Broadcaster response txid does not match submitted transaction"), "txid mismatch")
	}
	if response.Status == "REJECTED" {
		resolved := c.queryBSVBroadcaster(ctx, endpoint, response.TxID)
		if resolved.response == nil {
			return attemptResult{
				err:    errors.New("BSV Broadcaster REJECTED response could not be resolved to a txid-bound verdict"),
				reason: "rejected status lookup failed", cooldownReason: resolved.cooldownReason,
			}
		}
		return resolved
	}
	if finalBroadcastStatus(response.Status) {
		return attemptResult{response: response}
	}
	return attemptResult{response: c.pollBSVBroadcaster(ctx, endpoint, response)}
}

func (c *ARCClient) pollBSVBroadcaster(ctx context.Context, endpoint BroadcasterEndpoint, last *ARCResponse) *ARCResponse {
	pollCtx, cancel := context.WithTimeout(ctx, bsvPollWindow)
	defer cancel()
	ticker := time.NewTicker(bsvPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-pollCtx.Done():
			return last
		case <-ticker.C:
			result := c.queryBSVBroadcaster(pollCtx, endpoint, last.TxID)
			if result.response == nil || !strings.EqualFold(result.response.TxID, last.TxID) {
				continue
			}
			last = result.response
			if finalBroadcastStatus(last.Status) {
				return last
			}
		}
	}
}

func (c *ARCClient) queryBSVBroadcaster(ctx context.Context, endpoint BroadcasterEndpoint, txid string) attemptResult {
	headers := map[string]string{}
	if endpoint.APIKey != "" {
		headers["Authorization"] = "Bearer " + endpoint.APIKey
	}
	httpResult := c.doRequest(ctx, endpoint, http.MethodGet, "/tx/"+txid, nil, "", headers)
	if httpResult.err != nil {
		return attemptResult{err: httpResult.err, reason: httpResult.reason, cooldownReason: httpResult.cooldownReason}
	}
	if httpResult.status != http.StatusOK {
		return attemptResult{
			err:    fmt.Errorf("BSV Broadcaster status returned HTTP %d", httpResult.status),
			reason: fmt.Sprintf("HTTP %d", httpResult.status), cooldownReason: cooldownForStatus(httpResult.status),
			httpStatus: httpResult.status,
		}
	}
	var status bsvTransactionStatus
	if err := json.Unmarshal(httpResult.body, &status); err != nil {
		return failedAttempt(fmt.Errorf("parse BSV Broadcaster status: %w", err), "invalid response")
	}
	responseTxID, err := normalizeTxID(status.TxID)
	if err != nil {
		return failedAttempt(errors.New("BSV Broadcaster status has no valid txid"), "invalid txid")
	}
	if responseTxID != txid {
		return failedAttempt(errors.New("BSV Broadcaster status txid does not match queried transaction"), "txid mismatch")
	}
	if status.TxStatus == "" {
		return failedAttempt(errors.New("BSV Broadcaster status has no txStatus"), "missing status")
	}
	mappedStatus := mapBSVStatus(c.sanitizeRemoteText([]byte(status.TxStatus)), status.ExtraInfo)
	if mappedStatus == "REJECTED" && strings.TrimSpace(status.ExtraInfo) == "" {
		return failedAttempt(errors.New("BSV Broadcaster REJECTED status has no verdict detail"), "missing verdict detail")
	}
	return attemptResult{response: &ARCResponse{
		TxID:        responseTxID,
		Status:      mappedStatus,
		BlockHash:   status.BlockHash,
		BlockHeight: status.BlockHeight,
		MerklePath:  status.MerklePath,
	}}
}

func mapBSVStatus(status, extraInfo string) string {
	switch status {
	case "SEEN_MULTIPLE_NODES":
		return "SEEN_ON_NETWORK"
	case "IMMUTABLE":
		return "MINED"
	case "REJECTED":
		extra := strings.ToLower(strings.TrimSpace(extraInfo))
		if strings.HasPrefix(extra, "no network verdict") || strings.HasPrefix(extra, "parent rejected") {
			return "UNKNOWN"
		}
	}
	return status
}

func finalBroadcastStatus(status string) bool {
	return status == "SEEN_ON_NETWORK" || status == "MINED" || status == "REJECTED"
}
