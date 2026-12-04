package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// storageSubmitter sends node-minted UHRP advertisements through the same
// local tm_uhrp admission and broadcast path as an ordinary overlay submit.
func (rt *nodeRuntime) storageSubmitter() filestorage.SubmitAdvert {
	if rt.v3Eng == nil {
		return nil
	}
	return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		_, err := v3engine.Submit(ctx, rt.v3Eng, tagged, engine.SubmitModeCurrent, nil)
		return err
	}
}
