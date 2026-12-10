package main

import (
	"context"
	"net/http"
	"sync"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// gaspDependency4xxMemo lasts for one peer/topic pull (a 4xx under one topic
// says nothing about another). It remembers the final
// 4xx from a dependency request, after the compatibility 404 retry, so another
// root in the same pull does not ask that peer for the same unavailable input.
type gaspDependency4xxMemo struct {
	mu   sync.Mutex
	errs map[gaspDependency4xxKey]error
}

type gaspDependency4xxKey struct {
	peer     string
	outpoint transaction.Outpoint
}

func newGASPDependency4xxMemo() *gaspDependency4xxMemo {
	return &gaspDependency4xxMemo{errs: make(map[gaspDependency4xxKey]error)}
}

func (m *gaspDependency4xxMemo) get(peer string, outpoint transaction.Outpoint) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.errs[gaspDependency4xxKey{peer: peer, outpoint: outpoint}]
}

func (m *gaspDependency4xxMemo) remember(peer string, outpoint transaction.Outpoint, err error) {
	if m == nil || err == nil || gaspHTTPStatus(err) < http.StatusBadRequest || gaspHTTPStatus(err) >= http.StatusInternalServerError {
		return
	}
	m.mu.Lock()
	m.errs[gaspDependency4xxKey{peer: peer, outpoint: outpoint}] = err
	m.mu.Unlock()
}

type gaspDependency4xxMemoKey struct{}

// withGASPDependency4xxMemo starts a fresh memo: each peer/topic pull calls it.
func withGASPDependency4xxMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, gaspDependency4xxMemoKey{}, newGASPDependency4xxMemo())
}

func gaspDependency4xxMemoFrom(ctx context.Context) *gaspDependency4xxMemo {
	memo, _ := ctx.Value(gaspDependency4xxMemoKey{}).(*gaspDependency4xxMemo)
	return memo
}

type gaspDependencyPeerKey struct{}

func withGASPDependencyPeer(ctx context.Context, peer string) context.Context {
	return context.WithValue(ctx, gaspDependencyPeerKey{}, peer)
}

func gaspDependencyPeerFrom(ctx context.Context) string {
	peer, _ := ctx.Value(gaspDependencyPeerKey{}).(string)
	return peer
}
