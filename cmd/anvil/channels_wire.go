package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const channelCloseBroadcastDeadline = 30 * time.Second

func (rt *nodeRuntime) openChannels() (*channels.Service, error) {
	settings := rt.cfg.Channels
	if !settings.Enabled {
		return nil, nil
	}
	if rt.verifierWallet == nil {
		return nil, fmt.Errorf("channels.enabled requires an initialized node wallet")
	}
	store, err := channels.OpenStore(rt.cfg.Node.DataDir)
	if err != nil {
		return nil, err
	}
	service, err := channels.NewService(context.Background(), channels.Config{
		Enabled: true, CloseMarginBlocks: uint32(settings.CloseMarginBlocks),
		DefaultLockBlocks: uint32(settings.DefaultLockBlocks), MaxLockBlocks: uint32(settings.MaxLockBlocks),
		MinFeeSatoshis: uint64(settings.MinFeeSatoshis), MinOutputSatoshis: uint64(settings.MinOutputSatoshis),
		MaxPendingPerPayer: settings.MaxPendingPerPayer,
		MaxPending:         settings.MaxPending, MaxChannels: settings.MaxChannels,
		OpenExpirySeconds: int64(settings.OpenExpirySeconds), MaxBEEFBytes: settings.MaxBEEFBytes,
		StaleTipMinutes: settings.StaleTipMinutes, TerminalKeepBlocks: settings.TerminalKeepBlocks,
	}, store, rt.verifierWallet, rt.headerStore, rt.proofFetcher)
	if err != nil {
		return nil, err
	}
	// CH2-B: the close scheduler learns of each adopted tip from the header
	// store and otherwise passes once a minute; it stops with the runtime.
	// CH2-C: close outputs go to the earnings pot through the node wallet
	// handle, which carries the pots lock.
	scheduler := channels.NewScheduler(service, closeBroadcaster{rt.broadcaster}, channels.SchedulerOptions{
		Tips: rt.headerStore, Logger: rt.logger, Earnings: channels.NewEarningsPot(rt.verifierWallet),
	})
	scheduler.Start(context.Background())
	rt.addCleanup(scheduler.Stop)
	rt.channelScheduler = scheduler
	return service, nil
}

// closeBroadcaster sends a channel close the way the node sends its own
// wallet transactions: through ARC first, then into the local mempool and
// mesh once the network has it. Anything short of SEEN_ON_NETWORK, MINED or
// already-known is an error, so the scheduler retries at the next block.
type closeBroadcaster struct{ relay *txrelay.Broadcaster }

func (b closeBroadcaster) BroadcastClose(raw []byte) error {
	if b.relay == nil {
		return errors.New("no broadcaster configured")
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return fmt.Errorf("parse close: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), channelCloseBroadcastDeadline)
	defer cancel()
	answer, err := b.relay.BroadcastToARCTxContextWithOptions(ctx, tx, txrelay.SubmitOptions{ResolveDuplicates: true})
	if err != nil {
		return err
	}
	if answer == nil || answer.TxID != tx.TxID().String() {
		return errors.New("broadcaster answered for another transaction")
	}
	known := answer.AlreadyKnown || (answer.Accepted && (answer.Status == "SEEN_ON_NETWORK" || answer.Status == "MINED"))
	if !known {
		return fmt.Errorf("broadcast not accepted: %s", answer.Status)
	}
	_, err = b.relay.BroadcastRaw(raw)
	return err
}
