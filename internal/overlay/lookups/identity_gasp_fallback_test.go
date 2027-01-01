package lookups_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// This adapter supplies the older member listing without the optional scan.
type gaspFallbackStore struct {
	engine.Storage
	store *storage.Storage
}

func (s gaspFallbackStore) FindMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, beef bool) ([]*engine.Output, error) {
	return s.store.FindMemberUTXOsForTopic(ctx, topic, since, after, limit, beef)
}

func (s gaspFallbackStore) OpenTopicOutputFilter(ctx context.Context, topic string) (func(*transaction.Outpoint) (bool, error), func(), error) {
	// Keep the fixture buildable against the base, which lacks the option.
	type filterStore interface {
		OpenTopicOutputFilter(context.Context, string) (func(*transaction.Outpoint) (bool, error), func(), error)
	}
	if filter, ok := any(s.store).(filterStore); ok {
		return filter.OpenTopicOutputFilter(ctx, topic)
	}
	return nil, func() {}, nil
}

func TestIdentityGASPMemberFallback(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	tx, _, _ := lookups.IdentityServeCertificate(t, 47)
	op := f.Admit(t, tx, false)
	control := gaspInsert(t, f, gaspControl, overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}}))
	adapter := gaspFallbackStore{Storage: f.Store, store: f.Store}
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: adapter}))
	require.Empty(t, gaspPage(t, h, gaspIdentity, true, identityGASPCursor{}, 1).UTXOList)
	page := gaspPage(t, h, gaspControl, true, identityGASPCursor{}, 1)
	require.Len(t, page.UTXOList, 1)
	require.Equal(t, control, page.UTXOList[0].Outpoint())
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	page = gaspPage(t, h, gaspIdentity, true, identityGASPCursor{}, 1)
	require.Len(t, page.UTXOList, 1)
	require.Equal(t, op, page.UTXOList[0].Outpoint())
	gaspSpend(t, f, op)
	require.Empty(t, gaspPage(t, h, gaspIdentity, true, identityGASPCursor{}, 1).UTXOList)

	f.Store.SetClock(func() time.Time { return time.Unix(100, 0) })
	for i := range 5 {
		gaspInsert(t, f, gaspIdentity, lookups.IdentityServeCopy(t, tx, uint64(i+2)))
	}
	f.Store.SetClock(func() time.Time { return time.Unix(101, 0) })
	other, _, _ := lookups.IdentityServeCertificate(t, 52)
	visible := f.Admit(t, other, false)
	oldBound := storage.MemberScanBound
	storage.MemberScanBound = 2
	defer func() { storage.MemberScanBound = oldBound }()
	page = gaspPage(t, h, gaspIdentity, true, identityGASPCursor{}, 1)
	require.Len(t, page.UTXOList, 1)
	require.Equal(t, visible, page.UTXOList[0].Outpoint())
}

func TestIdentityGASPPublicTiedScore(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	f.Store.SetClock(func() time.Time { return time.Unix(123, 0) })
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	first, _, _ := lookups.IdentityServeCertificate(t, 47)
	second, _, _ := lookups.IdentityServeCertificate(t, 48)
	a, b := f.Admit(t, first, false), f.Admit(t, second, false)
	h := v3engine.NewHandlers(gaspEngine(t, f, true))
	one := gaspPage(t, h, gaspIdentity, false, identityGASPCursor{}, 1)
	require.NotNil(t, one.After, "score ties need an outpoint cursor")
	two := gaspPage(t, h, gaspIdentity, false, one.identityGASPCursor, 1)
	require.Len(t, one.UTXOList, 1)
	require.Len(t, two.UTXOList, 1)
	require.ElementsMatch(t, []*transaction.Outpoint{a, b}, []*transaction.Outpoint{one.UTXOList[0].Outpoint(), two.UTXOList[0].Outpoint()})
	require.Empty(t, gaspPage(t, h, gaspIdentity, false, two.identityGASPCursor, 1).UTXOList)
}

func TestIdentityGASPRevokedDependency(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	rootTemplate, _, _ := lookups.IdentityServeCertificate(t, 49)
	dependencyTx, _, _ := lookups.IdentityServeCertificate(t, 50)
	dependency := f.Admit(t, dependencyTx, false)
	rootTx := transaction.NewTransaction()
	rootTx.AddInputFromTx(dependencyTx, 0, nil)
	rootTx.Inputs[0].UnlockingScript = &script.Script{}
	rootTx.AddOutput(rootTemplate.Outputs[0])
	beef, err := transaction.NewBeefFromTransaction(rootTx)
	require.NoError(t, err)
	root := &transaction.Outpoint{Txid: *rootTx.TxID()}
	require.NoError(t, f.Store.InsertOutputs(t.Context(), gaspIdentity, &root.Txid, []uint32{0}, nil, beef, nil))
	h := v3engine.NewHandlers(gaspEngine(t, f, true))
	for _, member := range []bool{false, true} {
		gaspNode(t, h, gaspIdentity, member, root, dependency, http.StatusOK)
	}
	gaspSpend(t, f, dependency)
	require.NoError(t, f.Store.DeleteOutput(t.Context(), dependency, gaspIdentity))
	for _, member := range []bool{false, true} {
		gaspNode(t, h, gaspIdentity, member, root, dependency, http.StatusNotFound)
		gaspNode(t, h, gaspIdentity, member, root, root, http.StatusOK)
	}
}

func TestIdentityGASPSignedBuffer(t *testing.T) {
	for _, node := range []bool{false, true} {
		f := lookups.NewIdentityServeFixture(t)
		require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
		tx, _, _ := lookups.IdentityServeCertificate(t, 51)
		op := f.Admit(t, tx, false)
		h := v3engine.NewHandlers(gaspEngine(t, f, true))
		var payload any = gasp.InitialRequest{Limit: 1}
		if node {
			payload = map[string]any{"graphID": op.String(), "txid": op.Txid.String(), "outputIndex": 0}
		}
		rec := gaspRequest(t, h, gaspIdentity, true, node, payload, func() { gaspSpend(t, f, op) })
		if node {
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			require.NotContains(t, rec.Body.String(), "rawTx")
		} else {
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"UTXOList":[]`)
			require.Contains(t, rec.Body.String(), `"resume"`)
		}
	}
}
