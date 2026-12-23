package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/bsv-blockchain/go-sdk/util"
)

// defaultGASPRunBytes is overlay.gasp_max_run_bytes's default, used when the
// context carries no limit.
const defaultGASPRunBytes int64 = 1 << 30

// errGASPRunBytesReached is the cause a run is cancelled with when the node
// bytes it fetched reach the run's limit. It is not a failure of any peer or of
// the node: the run ends the way it does at its time limit (no pair is backed
// off) and the next run continues from the saved cursors.
var errGASPRunBytesReached = errors.New("GASP sync run reached its byte limit")

// gaspRunBytes counts the node bytes one sync run fetches, over all its peers,
// topics and pages, against overlay.gasp_max_run_bytes. The per-root limit
// (overlay.gasp_max_graph_bytes) bounds one graph; this bounds the run.
type gaspRunBytes struct {
	limit  int64
	used   atomic.Int64
	cancel context.CancelCauseFunc
}

// add counts n fetched bytes and ends the run once they pass the limit. A nil
// counter counts nothing.
func (b *gaspRunBytes) add(n int) {
	if b == nil || n <= 0 {
		return
	}
	if b.used.Add(int64(n)) > b.limit {
		b.cancel(errGASPRunBytesReached)
	}
}

type (
	gaspRunBytesKey     struct{}
	gaspRunByteLimitKey struct{}
)

// withGASPRunByteLimit carries overlay.gasp_max_run_bytes to the run loops,
// which are reached without a config of their own.
func withGASPRunByteLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, gaspRunByteLimitKey{}, limit)
}

func gaspRunByteLimitFrom(ctx context.Context) int64 {
	if limit, _ := ctx.Value(gaspRunByteLimitKey{}).(int64); limit > 0 {
		return limit
	}
	return defaultGASPRunBytes
}

func withGASPRunBytes(ctx context.Context, counter *gaspRunBytes) context.Context {
	return context.WithValue(ctx, gaspRunBytesKey{}, counter)
}

func gaspRunBytesFrom(ctx context.Context) *gaspRunBytes {
	counter, _ := ctx.Value(gaspRunBytesKey{}).(*gaspRunBytes)
	return counter
}

// gaspReplyTallyKey carries the tally of one node fetch's reply bytes.
type gaspReplyTallyKey struct{}

// withGASPReplyTally returns ctx carrying a tally of the reply bytes one node
// request reads (see gaspReplyCountingClient).
func withGASPReplyTally(ctx context.Context) (context.Context, *atomic.Int64) {
	tally := new(atomic.Int64)
	return context.WithValue(ctx, gaspReplyTallyKey{}, tally), tally
}

// gaspReplyCountingClient counts the bytes read from a node reply into the
// request's tally, whatever becomes of the reply: a refused status, a body that
// does not decode and a node that is not the one asked for were all downloaded,
// and count toward the run's limit as much as one that is kept.
type gaspReplyCountingClient struct{ base util.HTTPClient }

func (c gaspReplyCountingClient) Do(request *http.Request) (*http.Response, error) {
	response, err := c.base.Do(request)
	if err != nil || response == nil || response.Body == nil || !strings.HasSuffix(request.URL.Path, "/requestForeignGASPNode") {
		return response, err
	}
	if tally, _ := request.Context().Value(gaspReplyTallyKey{}).(*atomic.Int64); tally != nil {
		response.Body = &gaspCountedBody{ReadCloser: response.Body, tally: tally}
	}
	return response, nil
}

type gaspCountedBody struct {
	io.ReadCloser
	tally *atomic.Int64
}

func (b *gaspCountedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.tally.Add(int64(n))
	return n, err
}
