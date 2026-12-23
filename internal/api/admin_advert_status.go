package api

import (
	"context"
	"net/http"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
)

type AdvertPosting interface {
	Submit(context.Context, string, []byte, string, []string) (string, error)
	Pending(string) bool
	Status(string) (nodepost.Status, bool, error)
}

// AdvertActionState describes a wallet read-back for the exact reference.
type AdvertActionState string

const (
	AdvertActionUnsigned AdvertActionState = "unsigned"
	AdvertActionNoSend   AdvertActionState = "nosend"
	AdvertActionAborted  AdvertActionState = "aborted"
	AdvertActionSettled  AdvertActionState = "settled"
)

func (a *AdminAdvertisements) actionState(ctx context.Context, rev advertRevocation) AdvertActionState {
	if a.ActionState == nil {
		return ""
	}
	return a.ActionState(ctx, rev.Reference, rev.TxID)
}

func writeAdvertPending(w http.ResponseWriter, blocked bool) {
	reply := struct {
		codedError
		Journal string `json:"journal,omitempty"`
	}{codedError: codedError{Status: "error", Code: advertUnavailable,
		Description: advertPendingMessage, Error: advertPendingMessage}}
	if blocked {
		reply.Journal = "blocked"
	}
	writeJSON(w, http.StatusServiceUnavailable, reply)
}

type AdvertWithdrawalStatus struct {
	Key         string            `json:"key"`
	TxID        string            `json:"txid"`
	State       advertRevokeState `json:"state"`
	Chain       string            `json:"chain"`
	Replacement string            `json:"replacement_txid,omitempty"`
}

// AdvertList carries local rows and the operator's withdrawal status.
type AdvertList struct {
	Adverts     []federation.OwnedAdvertisement `json:"adverts"`
	Journal     string                          `json:"journal,omitempty"`
	Withdrawals []AdvertWithdrawalStatus        `json:"withdrawals,omitempty"`
}

func (j *advertJournal) withdrawals() []AdvertWithdrawalStatus {
	var rows []AdvertWithdrawalStatus
	for _, rev := range j.entries {
		key := advertPostKey(rev.Outpoints)
		status, held := j.posting[key]
		if rev.State == advertReserved && !held {
			continue
		}
		row := AdvertWithdrawalStatus{Key: key, TxID: rev.TxID.String(), State: rev.State, Chain: "untracked"}
		if held {
			row.TxID = status.TxID
			row.Chain = "pending"
			row.Replacement = status.Replacement
			if status.ReadbackFailed {
				row.Chain = "wallet_readback_failed"
			}
		}
		rows = append(rows, row)
	}
	return rows
}
