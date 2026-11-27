package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type submitRelease func(context.Context, []byte) (*txrelay.ARCResponse, error)

func broadcastJournal(ctx context.Context, path, sidecarDir string, journal *publishJournal, macKey []byte, store *journalStorage, submit submitRelease, backoff time.Duration) error {
	if submit == nil {
		return errors.New("release broadcaster is nil")
	}
	for i := range journal.Transactions {
		tx := &journal.Transactions[i]
		if tx.State == "accepted" {
			continue
		}
		ef, err := readBroadcastSidecar(sidecarDir, *tx)
		if err != nil {
			return err
		}
		accepted := false
		last := "no answer"
		for attempt := 1; attempt <= 3; attempt++ {
			response, submitErr := submit(ctx, ef)
			bound := submitErr == nil && response != nil && response.TxID == tx.Txid
			if bound && (response.Status == "SEEN_ON_NETWORK" || response.Status == "MINED") {
				accepted = true
				break
			}
			if bound && response.Status == "REJECTED" {
				return fmt.Errorf("broadcast %s refused: status %s", releasechain.BoundedQuote(tx.Name), releasechain.BoundedQuote(response.Status))
			}
			var httpErr *txrelay.ARCHTTPError
			if errors.As(submitErr, &httpErr) && httpErr.Refused() {
				return fmt.Errorf("broadcast %s refused: %w", releasechain.BoundedQuote(tx.Name), submitErr)
			}
			switch {
			case submitErr != nil:
				last = releasechain.BoundedQuote(submitErr.Error())
			case response == nil:
				last = "an empty answer"
			default:
				last = fmt.Sprintf("status %s for txid %s", releasechain.BoundedQuote(response.Status), releasechain.BoundedQuote(response.TxID))
			}
			if attempt < 3 && backoff > 0 {
				timer := time.NewTimer(backoff * time.Duration(1<<(attempt-1)))
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
		if !accepted {
			return fmt.Errorf("broadcast %s remained ambiguous (last answer: %s); run the same command again to resume", releasechain.BoundedQuote(tx.Name), last)
		}
		tx.State = "accepted"
		if err := store.writeJournal(path, journal, macKey); err != nil {
			return err
		}
	}
	return nil
}

func readBroadcastSidecar(dir string, entry journalTransaction) ([]byte, error) {
	path := sidecarPath(dir, entry.Txid)
	raw, err := readRegularCapped(path, releasechain.MaxJournalSidecarData)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != entry.SidecarSize {
		return nil, errors.New("journal sidecar size changed after validation")
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != entry.SidecarSHA256 {
		return nil, errors.New("journal sidecar hash changed after validation")
	}
	parsed, err := transaction.NewTransactionFromBytes(raw)
	if err != nil || parsed.TxID().String() != entry.Txid {
		return nil, errors.New("journal sidecar transaction changed after validation")
	}
	return raw, nil
}
