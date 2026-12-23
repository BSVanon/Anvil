package api

import (
	"context"
	"encoding/binary"
	"errors"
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

func (a *AdminAdvertisements) revocationTrackers(topics []string) []nodepost.Tracker {
	targets := make(map[string][]string)
	for _, topic := range topics {
		for _, target := range a.Trackers[topic] {
			url := strings.TrimRight(strings.TrimSpace(target), "/")
			if url != "" && !slices.Contains(targets[url], topic) {
				targets[url] = append(targets[url], topic)
			}
		}
	}
	urls := make([]string, 0, len(targets))
	for url := range targets {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	trackers := make([]nodepost.Tracker, 0, len(urls))
	for _, url := range urls {
		trackers = append(trackers, nodepost.Tracker{URL: url, Topics: targets[url]})
	}
	return trackers
}

func (j *advertJournal) readShared() (*advertJournal, error) {
	entries, receipts, err := j.a.Poster.ManualSnapshot(time.Now())
	if err != nil {
		return nil, errAdvertJournalBlocked
	}
	j.shared = make(map[string]nodepost.Entry)
	j.posting = make(map[string]nodepost.Status)
	for _, receipt := range receipts {
		id, err := chainhash.NewHashFromHex(receipt.TxID)
		if err != nil {
			return nil, errAdvertJournalBlocked
		}
		rev := advertRevocation{Selection: receipt.Selection, State: advertDone, TxID: id, Fee: receipt.Fee}
		if !rev.readOutpoints(receipt.Outpoints) {
			return nil, errAdvertJournalBlocked
		}
		j.entries = append(j.entries, rev)
	}
	for _, e := range entries {
		if e.Kind != nodepost.ManualWithdrawal {
			continue
		}
		rev := advertRevocation{
			Selection: e.Intent.Selection, Reference: []byte(e.Intent.Reference),
			State: advertReserved,
		}
		if !rev.readOutpoints(e.Intent.Outpoints) {
			return nil, errAdvertJournalBlocked
		}
		if e.Stage != nodepost.StageIntent {
			c := e.Original
			if e.Stage == nodepost.StageSettled && e.Replacement != nil && e.Replacement.TxID == e.Outcome {
				c = *e.Replacement
			}
			tx, id, err := advertSignedTx(c.Signed)
			if err != nil {
				return nil, errAdvertJournalBlocked
			}
			rev.TxID, rev.Fee = id, nodepost.AdvertFee(tx)
			rev.State = advertSubmitted
			if e.LocalAdmitted {
				rev.State = advertAdmitted
				if !slices.ContainsFunc(e.Trackers, func(t nodepost.Tracker) bool { return !t.Delivered }) {
					rev.State = advertDone
				}
			}
			if e.Lost() {
				rev.State = advertLost
			}
			if e.Stage == nodepost.StageSigned {
				j.posting[e.Key] = nodepost.Status{Key: e.Key, TxID: c.TxID, ReadbackFailed: e.ReadbackFailed}
				if e.Replacement != nil {
					status := j.posting[e.Key]
					status.Replacement = e.Replacement.TxID
					j.posting[e.Key] = status
				}
			}
		}
		j.entries = append(j.entries, rev)
		j.shared[e.Key] = e
	}
	return j, nil
}

func (j *advertJournal) prepareShared(ctx context.Context, rev advertRevocation, selected []federation.OwnedAdvertisement,
	build func(func([]byte, []string) error) (overlay.TaggedBEEF, chainhash.Hash, error),
) (string, int, error) {
	intent := nodepost.Intent{Selection: rev.Selection}
	for _, row := range selected {
		intent.Outpoints = append(intent.Outpoints, row.Outpoint.String())
		if !slices.Contains(intent.Names, row.TopicOrService) {
			intent.Names = append(intent.Names, row.TopicOrService)
		}
		topic := "tm_ship"
		if row.Protocol == overlay.ProtocolSLAP {
			topic = "tm_slap"
		}
		if !slices.Contains(intent.Topics, topic) {
			intent.Topics = append(intent.Topics, topic)
		}
	}
	key := advertPostKey(rev.Outpoints)
	// The one tracker choice shared with automatic withdrawals. An output of
	// a journaled mint that hasn't settled gets the pending answer, with
	// nothing reserved.
	route, err := j.a.Poster.RouteWithdrawal(intent.Outpoints, intent.Topics, j.a.revocationTrackers(intent.Topics))
	if err != nil {
		return "", -1, errAdvertPending
	}
	intent.Parent = route.Parent
	trackers := route.Trackers
	i := -1
	var reserveErr error
	tagged, id, err := build(func(ref []byte, inputs []string) error {
		rev.Reference = slices.Clone(ref)
		intent.Reference, intent.Reserved = string(ref), inputs
		if len(inputs) == 0 {
			reserveErr = nodepost.ErrInput
			return reserveErr
		}
		reserveErr = j.a.Poster.Reserve(key, nodepost.ManualWithdrawal, intent, trackers, time.Now())
		if reserveErr == nil {
			i = len(j.entries)
			j.entries = append(j.entries, rev)
		}
		return reserveErr
	})
	if err != nil {
		if errors.Is(reserveErr, nodepost.ErrDurability) {
			return "", i, errAdvertPending
		}
		if len(rev.Reference) > 0 && j.abortShared(ctx, key, rev, i >= 0) != nil {
			return "", i, errAdvertPending
		}
		return "", i, err
	}
	if i < 0 {
		return "", i, errAdvertPending
	}
	txid, err := j.submitShared(ctx, i, key, intent, tagged.Beef, id, true)
	return txid, i, err
}

func (j *advertJournal) resumeShared(ctx context.Context, i int) (string, error) {
	rev := j.entries[i]
	key := advertPostKey(rev.Outpoints)
	entry := j.shared[key]
	if entry.Stage != nodepost.StageIntent {
		if rev.State == advertDone {
			return rev.TxID.String(), nil
		}
		if rev.State == advertLost {
			return "", errAdvertLost
		}
		if entry.Replacement != nil && entry.Stage == nodepost.StageSigned {
			return rev.TxID.String(), errAdvertPending
		}
		return rev.TxID.String(), j.retrySharedDelivery(ctx, key)
	}
	action := j.a.actionState(ctx, rev)
	if action == AdvertActionAborted || action == AdvertActionUnsigned || entry.AbortPending {
		if entry.AbortPending && action != AdvertActionAborted && action != AdvertActionUnsigned && j.a.SignedAction != nil {
			_, rev.TxID = j.a.SignedAction(ctx, rev.Reference)
		}
		if err := j.abortShared(ctx, key, rev, true); err != nil {
			return "", err
		}
		j.entries = slices.Delete(j.entries, i, i+1)
		delete(j.shared, key)
		return "", nil
	}
	if j.a.SignedAction == nil {
		return "", errAdvertPending
	}
	raw, id := j.a.SignedAction(ctx, rev.Reference)
	if id == nil {
		return "", errAdvertPending
	}
	topics, err := j.recoveredAdvertTopics(ctx, rev, raw, *id)
	if err != nil || len(topics) != len(entry.Intent.Topics) ||
		slices.ContainsFunc(topics, func(topic string) bool { return !slices.Contains(entry.Intent.Topics, topic) }) {
		return "", errAdvertJournalBlocked
	}
	return j.submitShared(ctx, i, key, *entry.Intent, raw, *id, false)
}

// fresh means this request reserved and signed the action just now, so it
// was never posted. Recovery (a repeated request, startup, a restored
// journal) can't infer that from a refused write.
func (j *advertJournal) submitShared(ctx context.Context, i int, key string, intent nodepost.Intent, raw []byte, walletID chainhash.Hash, fresh bool) (string, error) {
	rev := j.entries[i]
	tx, id, err := advertSignedTx(raw)
	if err != nil || walletID != (chainhash.Hash{}) && *id != walletID || !rev.spendsSelection(tx) {
		return "", errAdvertJournalBlocked
	}
	funding := make([]string, 0, len(tx.Inputs))
	for _, input := range tx.Inputs {
		outpoint := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
		funding = append(funding, outpoint.String())
	}
	if !slices.Equal(intent.Reserved, funding) {
		return "", errAdvertJournalBlocked
	}
	if binary.LittleEndian.Uint32(raw) != transaction.ATOMIC_BEEF {
		raw, err = tx.AtomicBEEF(false)
		if err != nil {
			return "", errAdvertPending
		}
	}
	got, err := j.a.Posting.Submit(ctx, key, raw, intent.Reference, funding)
	if errors.Is(err, nodepost.ErrTooLarge) && !fresh {
		// Keep the reservation and the action; doctor names the wait.
		return "", errAdvertPending
	}
	if definite := errors.Is(err, nodepost.ErrNoChange) || errors.Is(err, nodepost.ErrTooLarge); definite {
		// Nothing was saved and the bytes were never posted: abort and release.
		rev.TxID = id
		if abortErr := j.abortShared(ctx, key, rev, true); abortErr != nil {
			return "", errAdvertPending
		}
		return "", err
	}
	if err != nil || got != id.String() {
		return "", errAdvertPending
	}
	rev.TxID, rev.Fee, rev.State = id, nodepost.AdvertFee(tx), advertSubmitted
	j.entries[i] = rev
	return got, j.retrySharedDelivery(ctx, key)
}

// retrySharedDelivery reports pending until the withdrawal is admitted and
// delivered, which starts only once it has settled.
func (j *advertJournal) retrySharedDelivery(ctx context.Context, key string) error {
	if j.a.RetryDelivery == nil {
		return errAdvertPending
	}
	if err := j.a.RetryDelivery(ctx, key); err != nil {
		return err
	}
	entries, err := j.a.Poster.Entries()
	if err != nil {
		return errAdvertPending
	}
	for _, e := range entries {
		if e.Key == key && (!e.LocalAdmitted || slices.ContainsFunc(e.Trackers, func(t nodepost.Tracker) bool { return !t.Delivered })) {
			return errAdvertPending
		}
	}
	return nil
}

func (j *advertJournal) abortShared(ctx context.Context, key string, rev advertRevocation, reserved bool) error {
	state := j.a.actionState(ctx, rev)
	if state == AdvertActionUnsigned || rev.TxID != nil && state == AdvertActionNoSend {
		if reserved && j.a.Poster.MarkAbort(key, string(rev.Reference)) != nil {
			return errAdvertPending
		}
		res, err := j.a.Advertiser.Wallet.AbortAction(ctx, wallet.AbortActionArgs{Reference: rev.Reference}, "")
		if err != nil || res == nil || !res.Aborted {
			return errAdvertPending
		}
	} else if state != AdvertActionAborted {
		return errAdvertPending
	}
	if reserved && j.a.Poster.ConfirmAbort(key, string(rev.Reference)) != nil {
		return errAdvertPending
	}
	return nil
}
