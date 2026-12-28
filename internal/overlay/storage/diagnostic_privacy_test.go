package storage

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestLogLeakAncillarySnapshotFailure(t *testing.T) {
	s, _ := newStore(t)
	subject := minedTx(0x01, 1)
	subject.MerklePath = soleTxBUMP(subject, 10)
	ancillary := minedTx(0x10, 1)
	ancillary.MerklePath = soleTxBUMP(ancillary, 20)
	storeTx(t, s, subject)
	storeTx(t, s, ancillary)
	op := &transaction.Outpoint{Txid: *subject.TxID(), Index: 0}
	out, err := s.FindOutput(ctxBg(), op, nil, nil, true)
	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.Beef)
	out.AncillaryTxids = append(out.AncillaryTxids, ancillary.TxID())

	const secret = "private snapshot detail"
	previous := snapshotBytes
	t.Cleanup(func() { snapshotBytes = previous })
	snapshotBytes = func(*transaction.Beef) ([]byte, error) { return nil, errors.New(secret) }

	capture := testlog.Start(t)
	require.NoError(t, s.LoadAncillaryBeef(ctxBg(), out))
	log := capture.Finish().Log
	require.Contains(t, log, "skipping every ancillary BEEF")
	require.NotContains(t, log, subject.TxID().String())
	require.NotContains(t, log, secret)
}
