package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

// Per-call timeouts. A scan reads the chain through external services at up
// to 30s per call and makes several calls, so it gets a long bound; a send
// waits for the broadcaster's answer.
const (
	walletReadTimeout = 60 * time.Second
	walletSendTimeout = 2 * time.Minute
	walletScanTimeout = 10 * time.Minute
)

// walletCLIMaxBody caps what the CLI reads back from the node. A longer
// answer is an error, never a silent truncation.
const walletCLIMaxBody = 8 << 20

// walletNode is the running node's local API, reached with the operator
// token from the config. The token is held here and sent only as a request
// header; no method on this type prints it.
type walletNode struct {
	base   string
	token  string
	client *http.Client
}

// newWalletNode builds the client for cfg's node. The API base is the
// node's own listen address (loopback when it listens on a wildcard), and
// the client checks who runs the listener before it writes the token.
func newWalletNode(cfg *config.Config) (*walletNode, error) {
	if cfg.API.AuthToken == "" {
		return nil, fmt.Errorf("no operator token configured, so the wallet routes are unavailable")
	}
	rememberOperatorNode(cfg)
	base := localAPIOrigin(cfg.Node.APIListen)
	return &walletNode{
		base:   base,
		token:  cfg.API.AuthToken,
		client: operatorClientFor(base, walletReadTimeout),
	}, nil
}

// afterWriteError is a failure after the request was written to the node
// (a timeout, a reset, an answer too large or unreadable): what the node did
// with the request is not known.
type afterWriteError struct{ err error }

func (e *afterWriteError) Error() string { return e.err.Error() }
func (e *afterWriteError) Unwrap() error { return e.err }

type walletRouteError struct {
	status  int
	message string
}

func (e *walletRouteError) Error() string { return e.message }

// call sends one request to a /wallet route and returns the status and
// body. A failure before the request was written says the node is not
// answering; one after it is an *afterWriteError. Neither names the token.
func (n *walletNode) call(method, path string, payload any, timeout time.Duration) (int, []byte, error) {
	var body io.Reader
	if encoded, ok := payload.(io.ReadCloser); ok {
		body = encoded
	} else if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, n.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+n.token)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	written := false
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) { written = info.Err == nil },
	}))
	n.client.Timeout = timeout
	response, err := n.client.Do(request)
	if err != nil {
		if refusal := listenerRefusal(err); refusal != nil {
			return 0, nil, refusal
		}
		if !written {
			return 0, nil, fmt.Errorf("the node is not answering at %s (is it running?); nothing was sent", n.base)
		}
		return 0, nil, &afterWriteError{fmt.Errorf("the connection to the node failed after the request was sent")}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, walletCLIMaxBody+1))
	if err != nil {
		return response.StatusCode, nil, &afterWriteError{fmt.Errorf("the node's answer could not be read")}
	}
	if len(data) > walletCLIMaxBody {
		return response.StatusCode, nil, &afterWriteError{fmt.Errorf("the node's answer is larger than %d bytes", walletCLIMaxBody)}
	}
	return response.StatusCode, data, nil
}

// routeError turns a non-200 answer into an error carrying the route's own
// "error" text, and its txid when it has one. Anything resembling the
// operator token is masked.
func (n *walletNode) routeError(status int, data []byte) error {
	var parsed struct {
		Error string `json:"error"`
		TxID  string `json:"txid"`
	}
	message := ""
	if json.Unmarshal(data, &parsed) == nil && parsed.Error != "" {
		message = fmt.Sprintf("the node answered %d: %s", status, parsed.Error)
		if parsed.TxID != "" {
			message += " (txid " + parsed.TxID + ")"
		}
	} else {
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden:
			message = fmt.Sprintf("the node refused the operator token (%d)", status)
		case http.StatusNotFound:
			message = "the node has no wallet routes (404): the node wallet is disabled"
		default:
			text := strings.TrimSpace(string(data))
			text = strings.ReplaceAll(text, n.token, "<redacted>")
			if len(text) > 200 {
				text = text[:200]
			}
			message = fmt.Sprintf("the node answered %d: %s", status, text)
		}
	}
	return &walletRouteError{status: status, message: strings.ReplaceAll(message, n.token, "<redacted>")}
}

// callOK calls a route and requires 200, returning the raw body.
func (n *walletNode) callOK(method, path string, payload any, timeout time.Duration) ([]byte, error) {
	status, data, err := n.call(method, path, payload, timeout)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, n.routeError(status, data)
	}
	return data, nil
}
