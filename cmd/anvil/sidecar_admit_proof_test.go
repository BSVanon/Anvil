package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/limits"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

func TestAdmissionFilterSeesProofBeforeStoredInputMerge(t *testing.T) {
	topic := "tm_bound"
	const height = overlaytest.FundingHeight + 1
	reg, calls := sizeDecisionFilter(t)
	topics := map[string][]byte{topic: decisionTopics()[topic]}
	funding := overlaytest.FundingTx()
	leftSibling, rightSibling := chainhash.Hash{1}, chainhash.Hash{2}
	leftPair := transaction.MerkleTreeParent(&leftSibling, funding.TxID())
	marked := true
	near, spend := decisionBEEFAtSizeWithProof(t, int(limits.MaxSubmitBody)-1, 2, func(tx *transaction.Transaction) {
		tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{
			{{Offset: 2, Hash: &rightSibling}, {Offset: 3, Hash: tx.TxID(), Txid: &marked}},
			{{Offset: 0, Hash: leftPair}},
		})
	})
	rightPair := transaction.MerkleTreeParent(&rightSibling, spend.TxID())
	funding.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{
		{{Offset: 0, Hash: &leftSibling}, {Offset: 1, Hash: funding.TxID(), Txid: &marked}},
		{{Offset: 1, Hash: rightPair}},
	})
	root, err := spend.MerklePath.ComputeRoot(spend.TxID())
	require.NoError(t, err)
	fundingRoot, err := funding.MerklePath.ComputeRoot(funding.TxID())
	require.NoError(t, err)
	require.Equal(t, root, fundingRoot)
	fundingBEEF, err := transaction.NewBeefFromTransaction(funding)
	require.NoError(t, err)
	merged, _, id, err := transaction.ParseBeef(near)
	require.NoError(t, err)
	require.NoError(t, merged.MergeBeef(fundingBEEF))
	mergedBytes, err := merged.AtomicBytes(id)
	require.NoError(t, err)
	require.Greater(t, int64(len(mergedBytes)), limits.MaxSubmitBody)

	addHeader := func(store *headers.Store) {
		previous, err := store.HashAtHeight(height - 1)
		require.NoError(t, err)
		hash := p2pchainhash.Hash(*root)
		require.NoError(t, store.AddHeaders(height, []*wire.BlockHeader{wire.NewBlockHeader(1, previous, &hash, 0x1d00ffff, 0)}))
	}
	configure := func(c *v3engine.Config) { c.Sidecars = reg }
	handler, _, chain, store := newDeclaredKnobEngineWithConfig(t, topics, nil, false, configure)
	addHeader(chain)
	require.NoError(t, store.InsertOutputs(t.Context(), topic, funding.TxID(), []uint32{0}, nil, fundingBEEF, nil))
	response := submitDecision(handler, near, `["tm_bound"]`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var steak map[string]struct{ OutputsToAdmit []uint32 }
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &steak))
	require.Equal(t, []uint32{0}, steak[topic].OutputsToAdmit)
	require.Equal(t, []int{len(near)}, calls(id.String()))

	source, _, chain, sourceStore := newDeclaredKnobEngineWithConfig(t, topics, nil, false, nil)
	addHeader(chain)
	sourceStore.SetClock(func() time.Time { return time.Unix(1000, 0) })
	_, err = v3engine.Submit(t.Context(), source.Engine, overlay.TaggedBEEF{Topics: []string{topic}, Beef: near}, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	require.NoError(t, sourceStore.DeleteOutput(t.Context(), &transaction.Outpoint{Txid: *id, Index: 1}, topic))

	target, _, chain, targetStore := newDeclaredKnobEngineWithConfig(t, topics, nil, false, configure)
	addHeader(chain)
	require.NoError(t, targetStore.InsertOutputs(t.Context(), topic, funding.TxID(), []uint32{0}, nil, fundingBEEF, nil))
	client := &gaspPeerClient{handler: canonicalGASPMux(source.Engine)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := withGASPGraphLimits(t.Context(), gaspGraphLimits{bytes: 40 << 20})
	cursor, err := syncCanonicalGASPPages(ctx, target.Engine, topic, standardSyncPeer, standardSyncPeer, standardSyncPeer, 1, 0, client, logger, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1000, cursor)
	require.Equal(t, []int{len(near), len(near), len(near)}, calls(id.String()))
	_, err = targetStore.FindOutput(ctx, &transaction.Outpoint{Txid: *id}, &topic, nil, false)
	require.NoError(t, err)
	_, err = targetStore.FindOutput(ctx, &transaction.Outpoint{Txid: *id, Index: 1}, &topic, nil, false)
	require.ErrorIs(t, err, engine.ErrNotFound)
}

func TestGASPStructuralAdmissionErrorSkipsInvalidItem(t *testing.T) {
	reg, _ := sizeDecisionFilter(t)
	tx := overlaytest.FundingTx()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	beef.Version = 0 // Sizing succeeds, SDK AtomicBytes rejects this version.
	_, err = reg.AdmitOutputs(t.Context(), "tm_bound", beef, tx.TxID(), []uint32{0})
	require.ErrorIs(t, err, engine.ErrInvalidTransaction)
	require.ErrorIs(t, err, sidecar.ErrInvalidAdmissionBEEF)
	require.NotErrorIs(t, err, sidecar.ErrAdmissionRequestTooLarge)
	require.True(t, isGASPItemRefusal(err))
	require.False(t, gaspFailureFailsPage(t.Context(), err))
	skips := &gaspSkipRecord{}
	skips.add(transaction.Outpoint{Txid: *tx.TxID()}, err)
	require.Contains(t, skips.firstSince(0, 1)[0].reason, "invalid admission BEEF")
	require.NotContains(t, skips.firstSince(0, 1)[0].reason, "size cap")
	require.False(t, reg.AdmissionPaused("tm_bound"))
}
