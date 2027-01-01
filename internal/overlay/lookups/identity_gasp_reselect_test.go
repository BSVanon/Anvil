package lookups_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

type gaspHandlerClient struct{ http.Handler }

func (c gaspHandlerClient) Do(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestIdentityGASPPublicSyncReselectsAfterStalledPartialPage(t *testing.T) {
	source := lookups.NewIdentityServeFixture(t)
	target := lookups.NewIdentityServeFixture(t)
	require.NoError(t, source.Service.RunIdentityEvidencePass(t.Context()))
	require.NoError(t, target.Service.RunIdentityEvidencePass(t.Context()))
	source.Store.SetClock(func() time.Time { return time.Unix(100, 0) })
	held, _, _ := lookups.IdentityServeCertificate(t, 83)
	source.Admit(t, held, false)
	target.Admit(t, held, false)
	revoked, _, _ := lookups.IdentityServeCertificate(t, 84)
	var spent *transaction.Outpoint
	for i := range 999 {
		source.Store.SetClock(func() time.Time { return time.Unix(int64(101+i), 0) })
		point := source.Admit(t, lookups.IdentityServeCopy(t, revoked, uint64(i+2)), false)
		if i == 0 {
			spent = point
		}
	}
	source.Store.SetClock(func() time.Time { return time.Unix(1100, 0) })
	independent, _, _ := lookups.IdentityServeCertificate(t, 85)
	// Anchor the independent row so the client can ingest it on its own.
	chain, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chain.Close()) })
	genesis, err := chain.HashAtHeight(0)
	require.NoError(t, err)
	root := p2phash.Hash(*independent.TxID())
	require.NoError(t, chain.AddHeaders(1, []*wire.BlockHeader{wire.NewBlockHeader(1, genesis, &root, 0x1d00ffff, 0)}))
	independent.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{{Hash: independent.TxID(), Txid: new(true)}}})
	live := source.Admit(t, independent, false)
	selections := 0
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{source.Store, func() {
		selections++
		if selections == 1 {
			gaspSpend(t, source, spent)
		}
	}}}))
	routes := http.NewServeMux()
	routes.HandleFunc("/requestSyncResponse", h.RequestSyncResponse)
	routes.HandleFunc("/requestForeignGASPNode", h.RequestForeignGASPNode)

	targetEngine, err := v3engine.New(&v3engine.Config{Storage: target.Store, LookupDB: target.DB, HeadersStore: chain,
		IdentityLookup: target.Service, BuiltinTopics: []string{gaspIdentity}})
	require.NoError(t, err)
	client := gasp.NewGASP(gasp.Params{
		Storage:         v3engine.NewGASPStorage(gaspIdentity, targetEngine, nil),
		Remote:          engine.NewOverlayGASPRemote("http://peer.invalid", gaspIdentity, gaspHandlerClient{routes}, 1),
		LastInteraction: 100,
		Unidirectional:  true,
		Topic:           gaspIdentity,
	})
	defer client.Close()
	require.NoError(t, client.Sync(t.Context(), "http://peer.invalid", engine.DefaultGASPSyncLimit))
	require.Equal(t, float64(1100), client.LastInteraction, "client completed without passing the held row")
	topic := gaspIdentity
	_, err = target.Store.FindOutput(t.Context(), live, &topic, nil, false)
	require.NoError(t, err)
}

func TestIdentityGASPPublicPageReselectsAfterRevocation(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	f.Store.SetClock(func() time.Time { return time.Unix(100, 0) })
	tx, _, _ := lookups.IdentityServeCertificate(t, 71)
	spent := f.Admit(t, tx, false)
	for i := range 999 {
		f.Admit(t, lookups.IdentityServeCopy(t, tx, uint64(i+2)), false)
	}
	f.Store.SetClock(func() time.Time { return time.Unix(101, 0) })
	independent, _, _ := lookups.IdentityServeCertificate(t, 72)
	live := f.Admit(t, independent, false)
	selections := 0
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{f.Store, func() {
		selections++
		if selections == 1 {
			gaspSpend(t, f, spent)
		}
	}}}))
	page := gaspPage(t, h, gaspIdentity, false, identityGASPCursor{}, 1000)
	require.Len(t, page.UTXOList, 1)
	require.Equal(t, live, page.UTXOList[0].Outpoint())
	require.Equal(t, 2, selections)
}

func TestIdentityGASPPublicPageRefusesRepeatedInvalidation(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	var outputs []*transaction.Outpoint
	for i := range 5 {
		f.Store.SetClock(func() time.Time { return time.Unix(int64(100+i), 0) })
		tx, _, _ := lookups.IdentityServeCertificate(t, byte(73+i))
		outputs = append(outputs, f.Admit(t, tx, false))
	}
	selections := 0
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{f.Store, func() {
		require.Less(t, selections, len(outputs))
		gaspSpend(t, f, outputs[selections])
		selections++
	}}}))
	rec := gaspRequest(t, h, gaspIdentity, false, false, gasp.InitialRequest{Limit: 1})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, "3", rec.Header().Get("Retry-After"))
	require.NotContains(t, rec.Body.String(), "UTXOList")
	require.Equal(t, 4, selections, "initial selection and three reselections")
}

func TestIdentityGASPPublicPageEmptySelection(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	selections := 0
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{f.Store, func() {
		selections++
	}}}))
	rec := gaspRequest(t, h, gaspIdentity, false, false, gasp.InitialRequest{Since: 100, Limit: 1})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page identityGASPPage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.NotNil(t, page.UTXOList)
	require.Empty(t, page.UTXOList)
	require.Equal(t, float64(100), page.Since)
	require.Nil(t, page.After)
	require.Equal(t, 1, selections)
}

func TestIdentityGASPPublicPageKeepsPartialSelection(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	f.Store.SetClock(func() time.Time { return time.Unix(100, 0) })
	independent, _, _ := lookups.IdentityServeCertificate(t, 81)
	live := f.Admit(t, independent, false)
	f.Store.SetClock(func() time.Time { return time.Unix(101, 0) })
	tx, _, _ := lookups.IdentityServeCertificate(t, 82)
	spent := f.Admit(t, tx, false)
	selections := 0
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{f.Store, func() {
		selections++
		if selections == 1 {
			gaspSpend(t, f, spent)
		}
	}}}))
	page := gaspPage(t, h, gaspIdentity, false, identityGASPCursor{}, 2)
	require.Len(t, page.UTXOList, 1)
	require.Equal(t, live, page.UTXOList[0].Outpoint())
	require.Equal(t, math.Nextafter(101, math.Inf(1)), page.Since)
	require.Equal(t, 1, selections)
}

func TestIdentityGASPPublicPageKeepsPartialSelectionPastTieCursor(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	f.Store.SetClock(func() time.Time { return time.Unix(100, 0) })
	first, _, _ := lookups.IdentityServeCertificate(t, 86)
	second, _, _ := lookups.IdentityServeCertificate(t, 87)
	after, live := f.Admit(t, first, false), f.Admit(t, second, false)
	if after.String() > live.String() {
		after, live = live, after
	}
	f.Store.SetClock(func() time.Time { return time.Unix(101, 0) })
	tx, _, _ := lookups.IdentityServeCertificate(t, 88)
	spent := f.Admit(t, tx, false)
	selections := 0
	h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{f.Store, func() {
		selections++
		if selections == 1 {
			gaspSpend(t, f, spent)
		}
	}}}))
	page := gaspPage(t, h, gaspIdentity, false, identityGASPCursor{Since: 100, After: after}, 2)
	require.Len(t, page.UTXOList, 1)
	require.Equal(t, live, page.UTXOList[0].Outpoint())
	require.Equal(t, float64(100), page.UTXOList[0].Score)
	require.Equal(t, math.Nextafter(101, math.Inf(1)), page.Since)
	require.Equal(t, 1, selections)
}

func TestIdentityGASPTopicPageCountsVisibleOutputs(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	var points []*transaction.Outpoint
	for i := range 3 {
		tx, _, _ := lookups.IdentityServeCertificate(t, byte(78+i))
		points = append(points, f.Admit(t, tx, false))
	}
	slices.SortFunc(points, func(a, b *transaction.Outpoint) int {
		return strings.Compare(a.Txid.String(), b.Txid.String())
	})
	f.WithholdMark(t, points[0], `{"code":"revelation_revoked"}`)
	var cursor []byte
	for _, want := range points[1:] {
		page, next, skipped, err := f.Store.FindTopicOutputsPage(t.Context(), gaspIdentity, cursor, 1)
		require.NoError(t, err)
		require.Zero(t, skipped)
		require.Len(t, page, 1)
		require.Equal(t, *want, page[0].Outpoint)
		require.NotEqual(t, cursor, next)
		cursor = next
	}
	page, next, _, err := f.Store.FindTopicOutputsPage(t.Context(), gaspIdentity, cursor, 1)
	require.NoError(t, err)
	require.Empty(t, page)
	require.Empty(t, next)
}
