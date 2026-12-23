package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func advertSelectionKey(identity string, selection AdvertRevokeSelection, named map[transaction.Outpoint]struct{}) string {
	switch {
	case selection.Stale:
		return identity + ":stale"
	case selection.All:
		return identity + ":all"
	default:
		keys := make([]string, 0, len(named))
		for outpoint := range named {
			keys = append(keys, outpoint.String())
		}
		sort.Strings(keys)
		return identity + ":" + strings.Join(keys, ",")
	}
}

func advertSpendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

// advertPostKey identifies the actual inputs regardless of request mode or order.
func advertPostKey(outpoints []transaction.Outpoint) string {
	keys := make([]string, len(outpoints))
	for i, outpoint := range outpoints {
		keys[i] = outpoint.String()
	}
	sort.Strings(keys)
	return fmt.Sprintf("withdraw:%x", sha256.Sum256([]byte(strings.Join(keys, ","))))
}

const advertPendingMessage = "pending, repeat the same request"

var errAdvertPending = errors.New(advertPendingMessage)

// RecoverRevocation resumes every pending selection from the journal.
func (a *AdminAdvertisements) RecoverRevocation(ctx context.Context) error {
	if !a.available() || a.Poster == nil || a.Posting == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.Advertiser.LockAdvertisementActions()()
	j, err := a.readAdvertJournal()
	if err != nil {
		return err
	}
	var recoveryErr error
	for i := len(j.entries) - 1; i >= 0; i-- {
		// A lost withdrawal has nothing left to recover.
		if state := j.entries[i].State; state != advertDone && state != advertLost {
			if _, err := j.resumeShared(ctx, i); err != nil {
				recoveryErr = errors.Join(recoveryErr, err)
			}
		}
	}
	return recoveryErr
}

func advertSignedTx(raw []byte) (*transaction.Transaction, *chainhash.Hash, error) {
	beef, _, id, err := transaction.ParseBeef(raw)
	if err == nil && beef != nil && id != nil {
		if tx := beef.FindTransactionForSigningByHash(id); tx != nil && *tx.TxID() == *id {
			return tx, id, nil
		}
	}
	return nil, nil, errors.New("invalid signed advertisement revocation BEEF")
}

func (j *advertJournal) recoveredAdvertTopics(ctx context.Context, rev advertRevocation, raw []byte, walletID chainhash.Hash) ([]string, error) {
	tx, id, err := advertSignedTx(raw)
	if err != nil || *id != walletID || !rev.spendsSelection(tx) {
		return nil, errAdvertPending
	}
	identity, _, _ := strings.Cut(rev.Selection, ":")
	if identity == "" {
		key, err := j.a.Advertiser.Wallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		if err != nil || key == nil || key.PublicKey == nil {
			return nil, errAdvertPending
		}
		identity = hex.EncodeToString(key.PublicKey.Compressed())
	}
	selected := make(map[transaction.Outpoint]bool, len(rev.Outpoints))
	for _, outpoint := range rev.Outpoints {
		selected[outpoint] = true
	}
	var topics []string
	for _, input := range tx.Inputs {
		if input.SourceTxOutput() == nil || input.UnlockingScript == nil || len(*input.UnlockingScript) == 0 {
			return nil, errAdvertPending
		}
		outpoint := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
		if !selected[outpoint] {
			continue
		}
		ad, err := federation.ParseAdvertisement(input.SourceTxScript())
		if err != nil || ad.IdentityKey != identity {
			return nil, errAdvertPending
		}
		topic := "tm_ship"
		if ad.Protocol == overlay.ProtocolSLAP {
			topic = "tm_slap"
		} else if ad.Protocol != overlay.ProtocolSHIP {
			return nil, errAdvertPending
		}
		if !slices.Contains(topics, topic) {
			topics = append(topics, topic)
		}
	}
	return topics, nil
}

func (j *advertJournal) respond(w http.ResponseWriter, i int, id string, err error) {
	switch {
	case id != "" && err != nil:
		writeJSON(w, http.StatusAccepted, struct {
			Status string `json:"status"`
			TxID   string `json:"txid"`
		}{"pending", id})
	case id != "":
		rev := j.entries[i]
		writeJSON(w, http.StatusOK, AdvertRevokeResult{TxID: id, Revoked: rev.Outpoints, FeeSatoshis: rev.Fee})
	case errors.Is(err, errAdvertJournalBlocked):
		writeAdvertPending(w, true)
	case errors.Is(err, errAdvertPending):
		writeAdvertPending(w, false)
	case errors.Is(err, nodepost.ErrTooLarge):
		writeAdvertError(w, http.StatusUnprocessableEntity, advertTooLarge)
	case errors.Is(err, errAdvertLost):
		writeAdvertError(w, http.StatusConflict, advertLostCode)
	default:
		writeAdvertError(w, http.StatusUnprocessableEntity, advertRevokeFailed)
	}
}
