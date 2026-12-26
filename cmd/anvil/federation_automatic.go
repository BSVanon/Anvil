package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type automaticAdvertPoster interface {
	Entries() ([]nodepost.Entry, error)
	DoctorUnknownTip() []doctor.Result
	Submit(context.Context, string, []byte, string, []string) (string, error)
	Reserve(string, nodepost.Kind, nodepost.Intent, []nodepost.Tracker, time.Time) error
	MarkAbort(string, string) error
	ConfirmAbort(string, string) error
	RetryDelivery(context.Context, time.Time, time.Duration, nodepost.Delivery) error
	RouteWithdrawal([]string, []string, []nodepost.Tracker) (nodepost.Route, error)
	Journaled(string) bool
}

type automaticAdvertWallet interface {
	BuildAdvertMint(context.Context, *ec.PrivateKey, sdk.CreateActionArgs, func(context.Context, string) ([]byte, error), func([]byte, string) error) (nodepost.Candidate, error)
	ReadAutomaticAdvert(context.Context, string) (nodepost.Candidate, wdk.TxStatus, error)
	AbortUnsharedAdvert(context.Context, string) error
}

type automaticAdvertRecord struct {
	Names []string
}

func (r automaticAdvertRecord) key() string {
	encoded, _ := json.Marshal(r.Names)
	return fmt.Sprintf("advert-%x", sha256.Sum256(encoded))
}

type automaticAdverts struct {
	mu        sync.Mutex
	poster    automaticAdvertPoster
	wallet    automaticAdvertWallet
	key       *ec.PrivateKey
	proofs    advertFundingProofs
	trackers  publicationTrackers
	retention *advertRetention
	now       func() time.Time
	blocked   bool
	logger    *slog.Logger
	refused   spendwatch.StrictRefusal // the current attempt's latest funding refusal, under mu
}

func openAutomaticAdverts(_ string, p automaticAdvertPoster, w automaticAdvertWallet, key *ec.PrivateKey, proofs advertFundingProofs) *automaticAdverts {
	return &automaticAdverts{poster: p, wallet: w, key: key, proofs: proofs, now: time.Now}
}

func (a *automaticAdverts) journaled(txid string) bool {
	return a.poster.Journaled(txid)
}

func (a *automaticAdverts) Mint(ctx context.Context, names, topics []string, args sdk.CreateActionArgs) (overlay.TaggedBEEF, error) {
	args.Labels = append(args.Labels, nodeaction.AutomaticAdvertLabel)
	return a.build(ctx, nodepost.Mint, names, topics, nil, "", func(keep func([]byte, string) error, held map[string]bool) (nodepost.Candidate, error) {
		return a.wallet.BuildAdvertMint(ctx, a.key, args, func(ctx context.Context, coin string) ([]byte, error) {
			if held[coin] {
				return nil, nil
			}
			beef, refusal := a.fundingCheck(ctx, coin)
			if len(beef) == 0 && refusal.EveryCoin() {
				return nil, wallet.ErrAdvertFunding
			}
			return beef, nil
		}, keep)
	})
}

func (a *automaticAdverts) Withdraw(ctx context.Context, names, topics []string, build func(func([]byte) error) (overlay.TaggedBEEF, error)) (overlay.TaggedBEEF, error) {
	return a.WithdrawSelected(ctx, names, topics, nil, build)
}

func (a *automaticAdverts) WithdrawSelected(ctx context.Context, names, topics, outpoints []string, build func(func([]byte) error) (overlay.TaggedBEEF, error)) (overlay.TaggedBEEF, error) {
	return a.build(ctx, nodepost.AutomaticWithdrawal, names, topics, outpoints, "", func(keep func([]byte, string) error, _ map[string]bool) (nodepost.Candidate, error) {
		tagged, err := build(func(reference []byte) error { return keep(reference, "") })
		return nodepost.Candidate{Signed: tagged.Beef}, err
	})
}

func (a *automaticAdverts) build(ctx context.Context, kind nodepost.Kind, names, topics, outpoints []string, parent string, build func(func([]byte, string) error, map[string]bool) (nodepost.Candidate, error)) (overlay.TaggedBEEF, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.blocked || len(names) == 0 || len(topics) == 0 {
		return overlay.TaggedBEEF{}, nodepost.ErrPending
	}
	names = slices.Clone(names)
	slices.Sort(names)
	names = slices.Compact(names)
	trackers := a.trackers.forTopics(topics)
	if kind == nodepost.AutomaticWithdrawal {
		// The one tracker choice shared with operator withdrawals.
		route, err := a.poster.RouteWithdrawal(outpoints, topics, trackers)
		if err != nil || parent != "" && route.Parent != parent {
			return overlay.TaggedBEEF{}, nodepost.ErrPending
		}
		parent, trackers = route.Parent, route.Trackers
	}
	key := (automaticAdvertRecord{Names: names}).key()
	if parent != "" {
		key += "-withdraw"
	}
	intent := nodepost.Intent{Names: names, Topics: topics, Outpoints: outpoints, Parent: parent}
	entries, err := a.poster.Entries()
	if err != nil {
		return overlay.TaggedBEEF{}, nodepost.ErrPending
	}
	for _, old := range entries {
		if old.Key == parent {
			continue
		}
		// An import whose names are unknown may cover any name.
		if old.Key == key || (old.LegacyNamesUnavailable() && !old.LocalAdmitted) ||
			(slices.ContainsFunc(names, func(name string) bool { return slices.Contains(old.AdvertNames(), name) })) {
			return overlay.TaggedBEEF{}, nodepost.ErrPending
		}
	}
	held := a.reservations(entries)
	a.refused = spendwatch.StrictRefusal{}
	candidate, err := build(func(reference []byte, mintInput string) error {
		intent.Reference = string(reference)
		if mintInput != "" {
			intent.Reserved = []string{mintInput}
		}
		return a.poster.Reserve(key, kind, intent, trackers, a.now())
	}, held)
	if err != nil {
		a.logFundingRefusal(err)
		if intent.Reference != "" && !errors.Is(err, nodepost.ErrDurability) {
			err = errors.Join(err, a.abortFresh(ctx, key, intent.Reference))
		}
		return overlay.TaggedBEEF{}, err
	}
	a.refused = spendwatch.StrictRefusal{}
	tagged, err := a.submit(ctx, key, intent, candidate, held)
	a.logFundingRefusal(err)
	if errors.Is(err, wallet.ErrAdvertFunding) || errors.Is(err, nodepost.ErrInput) ||
		errors.Is(err, nodepost.ErrNoChange) || errors.Is(err, nodepost.ErrNotWritten) {
		if abortErr := a.abort(ctx, key, intent.Reference); abortErr != nil {
			err = errors.Join(nodepost.ErrPending, err, abortErr)
		}
	}
	return tagged, err
}

func (a *automaticAdverts) reservations(entries []nodepost.Entry) map[string]bool {
	held := make(map[string]bool)
	for _, entry := range entries {
		switch entry.Stage {
		case nodepost.StageSigned:
			for _, coin := range entry.Original.Funding {
				held[coin] = true
			}
		case nodepost.StageIntent:
			for _, coin := range entry.Intent.Reserved {
				held[coin] = true
			}
			for _, coin := range entry.Intent.Outpoints {
				held[coin] = true
			}
		}
	}
	// Keep the gate's existing readback guard for a held posting-only action.
	for _, row := range a.poster.DoctorUnknownTip() {
		if coin, ok := row.Fields["coin"].(string); ok {
			held[coin] = true
		}
	}
	return held
}

func (a *automaticAdverts) submit(ctx context.Context, key string, intent nodepost.Intent, candidate nodepost.Candidate, held map[string]bool) (overlay.TaggedBEEF, error) {
	tx, err := transaction.NewTransactionFromBEEF(candidate.Signed)
	if err != nil || candidate.TxID != "" && candidate.TxID != tx.TxID().String() {
		return overlay.TaggedBEEF{}, nodepost.ErrInput
	}
	coins := advertInputs(tx)
	if len(coins) == 0 || len(intent.Reserved) > 0 && !slices.Equal(coins, intent.Reserved) {
		return overlay.TaggedBEEF{}, nodepost.ErrInput
	}
	for _, coin := range coins {
		if held[coin] {
			return overlay.TaggedBEEF{}, wallet.ErrAdvertFunding
		}
		if beef, _ := a.fundingCheck(ctx, coin); len(beef) == 0 {
			return overlay.TaggedBEEF{}, wallet.ErrAdvertFunding
		}
	}
	id, err := a.poster.Submit(ctx, key, candidate.Signed, intent.Reference, coins)
	if err != nil {
		return overlay.TaggedBEEF{}, err
	}
	if id != tx.TxID().String() {
		return overlay.TaggedBEEF{}, nodepost.ErrPending
	}
	return overlay.TaggedBEEF{Beef: candidate.Signed, Topics: intent.Topics}, nil
}

// fundingCheck is the fresh funding check of coin under mu, keeping a
// refusal for the attempt's log line.
func (a *automaticAdverts) fundingCheck(ctx context.Context, coin string) ([]byte, spendwatch.StrictRefusal) {
	beef, refusal := a.proofs.check(ctx, coin, "")
	if len(beef) == 0 {
		a.refused = refusal
	}
	return beef, refusal
}

// logFundingRefusal writes the attempt's one Info line when err is a funding
// refusal a check explained.
func (a *automaticAdverts) logFundingRefusal(err error) {
	if a.logger != nil && a.refused.Reason != "" && errors.Is(err, wallet.ErrAdvertFunding) {
		a.logger.Info("advert funding check refused", "class", a.refused.Reason, "provider", a.refused.Provider)
	}
}

func (a *automaticAdverts) abort(ctx context.Context, key, reference string) error {
	if err := a.poster.MarkAbort(key, reference); err != nil {
		return err
	}
	if err := a.wallet.AbortUnsharedAdvert(ctx, reference); err != nil {
		return err
	}
	return a.poster.ConfirmAbort(key, reference)
}

func (a *automaticAdverts) abortFresh(ctx context.Context, key, reference string) error {
	// A rejected reservation may leave only a provably unsigned wallet action.
	_, state, err := a.wallet.ReadAutomaticAdvert(ctx, reference)
	if err != nil {
		return err
	}
	if state != wdk.TxStatusUnsigned {
		return a.abort(ctx, key, reference)
	}
	if err := a.wallet.AbortUnsharedAdvert(ctx, reference); err != nil {
		return err
	}
	err = a.poster.ConfirmAbort(key, reference)
	if errors.Is(err, nodepost.ErrPending) {
		return nil
	}
	return err
}
