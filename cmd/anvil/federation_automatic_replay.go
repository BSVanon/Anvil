package main

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func (a *automaticAdverts) recoverIntents(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.blocked {
		return nodepost.ErrDurability
	}
	entries, err := a.poster.Entries()
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if entry.Stage == nodepost.StageIntent &&
			(entry.Kind == nodepost.Mint || entry.Kind == nodepost.AutomaticWithdrawal) {
			result = errors.Join(result, a.recoverIntent(ctx, entry))
		}
	}
	return result
}

func (a *automaticAdverts) recoverIntent(ctx context.Context, entry nodepost.Entry) error {
	ref := entry.Intent.Reference
	candidate, state, err := a.wallet.ReadAutomaticAdvert(ctx, ref)
	if err != nil {
		return err
	}
	switch {
	case state == wdk.TxStatusAborted:
		return a.poster.ConfirmAbort(entry.Key, ref)
	case entry.AbortPending || state == wdk.TxStatusUnsigned:
		return a.abort(ctx, entry.Key, ref)
	case state == wdk.TxStatusNoSend:
		// A failed verification leaves a restored signed action held.
		_, err := a.submit(ctx, entry.Key, *entry.Intent, candidate, nil)
		return err
	default:
		return nodepost.ErrPending
	}
}
