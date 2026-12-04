package main

import (
	"context"
	"fmt"

	"github.com/BSVanon/Anvil/internal/channels"
)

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
	return channels.NewService(context.Background(), channels.Config{
		Enabled: true, CloseMarginBlocks: uint32(settings.CloseMarginBlocks),
		DefaultLockBlocks: uint32(settings.DefaultLockBlocks), MaxLockBlocks: uint32(settings.MaxLockBlocks),
		MinFeeSatoshis: uint64(settings.MinFeeSatoshis), MinOutputSatoshis: uint64(settings.MinOutputSatoshis),
		MaxPendingPerPayer: settings.MaxPendingPerPayer,
		MaxPending:         settings.MaxPending, MaxChannels: settings.MaxChannels,
		OpenExpirySeconds: int64(settings.OpenExpirySeconds), MaxBEEFBytes: settings.MaxBEEFBytes,
	}, store, rt.verifierWallet, rt.headerStore, rt.proofFetcher)
}
