package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/util"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type brc31HTTPClient struct {
	fetch *authhttp.AuthFetch
}

func newBRC31HTTPClient(wallet sdkwallet.Interface, logger *slog.Logger) util.HTTPClient {
	client := newMemberGASPHTTPClient(netguard.OverlayTransport(netguard.TrustedTransport(netguard.Options{})))
	raw := &brc31HTTPClient{fetch: authhttp.New(wallet, authhttp.WithHttpClient(client), authhttp.WithLogger(logger))}
	return memberGASPResponseCapClient{base: raw}
}

// newMemberGASPHTTPClient is the client under the BRC-31 fetch of a named
// peer. Every exchange is bounded by netguard.GASPReadMax, the longest the
// plain route's guard gives one GASP reply, so a peer that stalls or trickles
// cannot hold a sync run to its time limit; and every reply is capped (see
// memberGASPResponseCapTransport).
func newMemberGASPHTTPClient(base http.RoundTripper) *http.Client {
	return &http.Client{Transport: memberGASPResponseCapTransport{base: base}, Timeout: memberGASPExchangeTimeout}
}

// memberGASPResponseCapTransport caps the reply body of every exchange: the
// signed GASP node and the handshake at their own limits, and any other reply
// (the sync response, and a plain reply the BRC-31 client takes from a peer
// that does not speak BRC-31) at netguard.MaxResponseBytes, the cap the plain
// route's guard puts on every reply.
type memberGASPResponseCapTransport struct{ base http.RoundTripper }

func (t memberGASPResponseCapTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(request.URL.Path, "/requestForeignGASPNode") {
		response.Body = http.MaxBytesReader(nil, response.Body, v3engine.MaxSignedMemberGASPNodeResponseBytes)
	}
	if strings.HasSuffix(request.URL.Path, "/.well-known/auth") {
		limit := int64(memberBRC31AuthResponseBytes)
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			limit = memberBRC31AuthErrorResponseBytes
		}
		response.Body = http.MaxBytesReader(nil, response.Body, limit)
		return response, nil
	}
	if !strings.HasSuffix(request.URL.Path, "/requestForeignGASPNode") {
		response.Body = http.MaxBytesReader(nil, response.Body, netguard.MaxResponseBytes)
	}
	return response, nil
}

// memberGASPExchangeTimeout bounds one whole exchange through the named-peer
// client, the longest the plain route's guard gives one GASP reply. A variable
// only so a test can shorten it.
var memberGASPExchangeTimeout = netguard.GASPReadMax

// memberGASPDeadlineGrace is how far past the transport's own timeout the
// request context's deadline falls. The BRC-31 fetch hands its result to the
// caller over an unbuffered channel and never receives again once its context
// is done, so a deadline that fires first strands the fetch's goroutine for
// good. With the transport's timeout first, a stalled handshake or general
// request ends by the transport's error and the fetch is received; the
// context's deadline then only bounds what the transport does not.
//
// Known residue, bounded and upstream: the plain request the SDK falls back to
// when a handshake answer is not 2xx uses the SDK's own bare client, which has
// no timeout, so only this context deadline ends it, and the fetch's goroutine
// is stranded when it fires. A fetch also makes more than one exchange (the
// handshake, then the request), so a peer that delays each can outlast the sum
// of the timeouts. Each case strands one small goroutine per stalled exchange,
// only for a peer the operator named, and only until the process restarts; the
// defect is the go-sdk's (authhttp.go: an unbuffered result channel and a bare
// fallback client), which this code cannot change. A variable only so a test
// can shorten it.
var memberGASPDeadlineGrace = 5 * time.Second

// memberGASPResponseCapClient bounds every exchange the named-peer sync makes,
// including the plain request the BRC-31 client falls back to when a handshake
// fails: that request uses the SDK's own bare client, which skips
// memberGASPResponseCapTransport and its timeout. So the deadline rides on the
// request context (which the fallback honours) and the cap sits on the body the
// caller reads.
type memberGASPResponseCapClient struct{ base util.HTTPClient }

func (c memberGASPResponseCapClient) Do(request *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(request.Context(), memberGASPExchangeTimeout+memberGASPDeadlineGrace)
	response, err := c.base.Do(request.WithContext(ctx))
	if err != nil || response == nil {
		cancel()
		return response, err
	}
	limit := int64(netguard.MaxResponseBytes)
	if strings.HasSuffix(request.URL.Path, "/requestForeignGASPNode") {
		limit = v3engine.MaxMemberGASPNodeResponseBytes
	}
	response.Body = &memberGASPBoundedBody{
		ReadCloser: http.MaxBytesReader(nil, response.Body, limit),
		cancel:     cancel,
	}
	return response, nil
}

// memberGASPBoundedBody releases the exchange deadline when the body closes.
type memberGASPBoundedBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *memberGASPBoundedBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func (c *brc31HTTPClient) Do(req *http.Request) (*http.Response, error) {
	var body []byte
	var err error
	if req.Body != nil {
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	headers := make(map[string]string, len(req.Header))
	for name := range req.Header {
		headers[name] = req.Header.Get(name)
	}
	return c.fetch.Fetch(req.Context(), req.URL.String(), &authhttp.SimplifiedFetchRequestOptions{
		Method: req.Method, Headers: headers, Body: body,
	})
}
