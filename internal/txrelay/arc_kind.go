package txrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

const maxBroadcasterResponse = 1 << 20

type httpAttempt struct {
	status         int
	body           []byte
	err            error
	reason         string
	cooldownReason string
}

func (c *ARCClient) doRequest(ctx context.Context, endpoint BroadcasterEndpoint, method, path string, body []byte, contentType string, headers map[string]string) httpAttempt {
	req, err := http.NewRequestWithContext(ctx, method, endpoint.URL+path, bytes.NewReader(body))
	if err != nil {
		return httpAttempt{err: &safeRequestError{message: "create request failed", cause: err}, reason: "request creation failed"}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for name, value := range headers {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := c.client.Do(req)
	if err != nil {
		message := "request failed"
		reason := cooldownTransportError
		cooldown := cooldownTransportError
		if errors.Is(err, context.DeadlineExceeded) {
			message = "request timed out"
			reason = cooldownRequestTimeout
			cooldown = cooldownRequestTimeout
		} else if errors.Is(err, context.Canceled) {
			// The cause stays hidden (it carries the URL); its kind is safe to name.
			message = "request failed: " + context.Canceled.Error()
			reason = "request canceled"
		}
		return httpAttempt{
			err: &safeRequestError{message: message, cause: err}, reason: reason, cooldownReason: cooldown,
		}
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxBroadcasterResponse {
		return httpAttempt{
			err:    &safeRequestError{message: "broadcaster response exceeds size limit"},
			reason: "oversized response",
		}
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBroadcasterResponse+1))
	if err != nil {
		return httpAttempt{
			err:    &safeRequestError{message: "read response failed", cause: err},
			reason: cooldownResponseRead, cooldownReason: cooldownResponseRead,
		}
	}
	if len(responseBody) > maxBroadcasterResponse {
		return httpAttempt{
			err:    &safeRequestError{message: "broadcaster response exceeds size limit"},
			reason: "oversized response",
		}
	}
	return httpAttempt{status: resp.StatusCode, body: responseBody}
}

type safeRequestError struct {
	message string
	cause   error
}

func (e *safeRequestError) Error() string { return e.message }
func (e *safeRequestError) Unwrap() error { return e.cause }

func cooldownForStatus(status int) string {
	if status == http.StatusTooManyRequests || (status >= 500 && status <= 599) {
		return fmt.Sprintf("HTTP %d", status)
	}
	return ""
}

func (c *ARCClient) submitARC(ctx context.Context, endpoint BroadcasterEndpoint, input submitInput) attemptResult {
	headers := map[string]string{}
	if endpoint.APIKey != "" {
		headers["Authorization"] = "Bearer " + endpoint.APIKey
	}
	httpResult := c.doRequest(ctx, endpoint, http.MethodPost, "/v1/tx", input.wire, "application/octet-stream", headers)
	if httpResult.err != nil {
		return attemptResult{err: httpResult.err, reason: httpResult.reason, cooldownReason: httpResult.cooldownReason}
	}
	if httpResult.status != http.StatusOK && httpResult.status != http.StatusCreated {
		err := &ARCHTTPError{StatusCode: httpResult.status, Body: c.sanitizeRemoteText(httpResult.body)}
		return attemptResult{err: err, reason: fmt.Sprintf("HTTP %d", httpResult.status), cooldownReason: cooldownForStatus(httpResult.status)}
	}
	var response ARCResponse
	if err := json.Unmarshal(httpResult.body, &response); err != nil {
		return failedAttempt(fmt.Errorf("parse ARC response: %w", err), "invalid response")
	}
	response.Status = c.sanitizeRemoteText([]byte(response.Status))
	if response.TxID != input.txid {
		return failedAttempt(errors.New("ARC response txid does not match submitted transaction"), "txid mismatch")
	}
	return attemptResult{response: &response}
}

// statusRequest is every status query's one HTTP request: GET /v1/tx/{txid}
// for arc, /tx/{txid} for bsv-broadcaster. A reply that arrived, at any HTTP
// status, also goes to the status observer when one is set.
func (c *ARCClient) statusRequest(ctx context.Context, endpoint BroadcasterEndpoint, txid string) httpAttempt {
	path := "/v1/tx/" + txid
	if endpoint.Kind == BroadcasterBSVBroadcaster {
		path = "/tx/" + txid
	}
	headers := map[string]string{}
	if endpoint.APIKey != "" {
		headers["Authorization"] = "Bearer " + endpoint.APIKey
	}
	httpResult := c.doRequest(ctx, endpoint, http.MethodGet, path, nil, "", headers)
	if httpResult.err == nil && c.statusObserver != nil {
		c.statusObserver(txid, httpResult.body)
	}
	return httpResult
}

func (c *ARCClient) queryARC(ctx context.Context, endpoint BroadcasterEndpoint, txid string) attemptResult {
	httpResult := c.statusRequest(ctx, endpoint, txid)
	if httpResult.err != nil {
		return attemptResult{err: httpResult.err, reason: httpResult.reason, cooldownReason: httpResult.cooldownReason}
	}
	if httpResult.status != http.StatusOK {
		return attemptResult{
			err:    fmt.Errorf("ARC returned %d: %s", httpResult.status, c.sanitizeRemoteText(httpResult.body)),
			reason: fmt.Sprintf("HTTP %d", httpResult.status), cooldownReason: cooldownForStatus(httpResult.status),
			httpStatus: httpResult.status,
		}
	}
	var response ARCResponse
	if err := json.Unmarshal(httpResult.body, &response); err != nil {
		return failedAttempt(fmt.Errorf("parse ARC response: %w", err), "invalid response")
	}
	response.Status = c.sanitizeRemoteText([]byte(response.Status))
	if response.TxID != txid {
		return failedAttempt(errors.New("ARC status txid does not match queried transaction"), "txid mismatch")
	}
	if response.Status == "" {
		return failedAttempt(errors.New("ARC status response has no txStatus"), "missing status")
	}
	return attemptResult{response: &response}
}
