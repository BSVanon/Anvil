package lookups_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

const gaspIdentity = topics.IdentityTopicName
const gaspControl = "tm_fixture"

type identityGASPCursor struct {
	Since float64               `json:"since"`
	After *transaction.Outpoint `json:"after,omitempty"`
}

type identityGASPPage struct {
	UTXOList []*gasp.Output `json:"UTXOList"`
	identityGASPCursor
	Resume *identityGASPCursor `json:"resume"`
}

type gaspsBeforeSigning struct {
	http.ResponseWriter
	render func()
}

func (w *gaspsBeforeSigning) BeforeSigning(render func()) { w.render = render }

func gaspRequest(t *testing.T, h *v3engine.Handlers, topic string, member bool, node bool, payload any, beforeSigning ...func()) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	path, handler := "/requestSyncResponse", h.RequestSyncResponse
	if node {
		path, handler = "/requestForeignGASPNode", h.RequestForeignGASPNode
	}
	if member {
		path = "/member" + path
		handler = h.MemberRequestSyncResponse
		if node {
			handler = h.MemberRequestForeignGASPNode
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)).WithContext(t.Context())
	req.Header.Set("X-BSV-Topic", topic)
	rec := httptest.NewRecorder()
	if member {
		guard := routeguard.New(32<<20, 4, 4, time.Millisecond)
		outer := httptest.NewRequest(http.MethodPost, path, nil)
		ticket, err := guard.Begin(rec, outer, true)
		require.NoError(t, err)
		defer ticket.Close()
		_, err = ticket.ReadBody(rec, outer, routeguard.GASPRoute)
		require.NoError(t, err)
		req = req.WithContext(routeguard.WithResponseTicket(req.Context(), ticket))
	}
	if len(beforeSigning) == 0 {
		handler(rec, req)
	} else {
		buffered := &gaspsBeforeSigning{ResponseWriter: rec}
		handler(buffered, req)
		beforeSigning[0]()
		if buffered.render != nil {
			buffered.render()
		}
	}
	return rec
}

func gaspPage(t *testing.T, h *v3engine.Handlers, topic string, member bool, cursor identityGASPCursor, limit uint32) identityGASPPage {
	t.Helper()
	rec := gaspRequest(t, h, topic, member, false, struct {
		identityGASPCursor
		Version int    `json:"version"`
		Limit   uint32 `json:"limit"`
	}{cursor, 1, limit})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page identityGASPPage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	return page
}

func gaspNode(t *testing.T, h *v3engine.Handlers, topic string, member bool, root, op *transaction.Outpoint, status int) {
	t.Helper()
	rec := gaspRequest(t, h, topic, member, true, map[string]any{"graphID": root.String(), "txid": op.Txid.String(), "outputIndex": op.Index})
	require.Equal(t, status, rec.Code, "%.250s", rec.Body.String())
	if status == http.StatusOK {
		var node gasp.Node
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &node))
		tx, err := transaction.NewTransactionFromHex(node.RawTx)
		require.NoError(t, err)
		require.Equal(t, op.Txid, *tx.TxID())
		require.Equal(t, op.Index, node.OutputIndex)
	}
}

func gaspRequireView(t *testing.T, eng *engine.Engine, member bool, topic string, visible *transaction.Outpoint, hidden ...*transaction.Outpoint) {
	t.Helper()
	h := v3engine.NewHandlers(eng)
	page := gaspPage(t, h, topic, member, identityGASPCursor{}, 10)
	if visible == nil {
		require.Empty(t, page.UTXOList)
	} else {
		require.Len(t, page.UTXOList, 1)
		require.Equal(t, visible, page.UTXOList[0].Outpoint())
		gaspNode(t, h, topic, member, visible, visible, http.StatusOK)
	}
	for _, op := range hidden {
		gaspNode(t, h, topic, member, op, op, http.StatusNotFound)
		if visible != nil {
			gaspNode(t, h, topic, member, op, visible, http.StatusNotFound)
		}
	}
}

func gaspEngine(t *testing.T, f lookups.IdentityServeFixture, enabled bool) *engine.Engine {
	t.Helper()
	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hs.Close()) })
	cfg := &v3engine.Config{Storage: f.Store, LookupDB: f.DB, HeadersStore: hs, IdentityLookup: f.Service,
		BuiltinTopics: []string{gaspIdentity}}
	if !enabled {
		cfg.Storage = storage.New(f.DB)
		cfg.BuiltinTopics = []string{}
		cfg.IdentityLookup = nil
	}
	eng, err := v3engine.New(cfg)
	require.NoError(t, err)
	return eng
}

func gaspInsert(t *testing.T, f lookups.IdentityServeFixture, topic string, tx *transaction.Transaction) *transaction.Outpoint {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	op := &transaction.Outpoint{Txid: *tx.TxID()}
	require.NoError(t, f.Store.InsertOutputs(t.Context(), topic, &op.Txid, []uint32{0}, nil, beef, nil))
	return op
}

func gaspSpend(t *testing.T, f lookups.IdentityServeFixture, op *transaction.Outpoint) {
	t.Helper()
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, gaspIdentity, &chainhash.Hash{1}))
}

func TestIdentityGASPReplay(t *testing.T) {
	lookups.ExerciseIdentityGASPReplay(t, func(eng *engine.Engine, op *transaction.Outpoint) {
		for _, member := range []bool{false, true} {
			gaspRequireView(t, eng, member, gaspIdentity, nil, op)
		}
	})
}

func TestIdentityGASPRevelationOrders(t *testing.T) {
	for _, copyFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("copyFirst=%t", copyFirst), func(t *testing.T) {
			f := lookups.NewIdentityServeFixture(t)
			eng := gaspEngine(t, f, true)
			require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
			tx, _, _ := lookups.IdentityServeCertificate(t, 43)
			o := f.Admit(t, tx, false)
			copy := lookups.IdentityServeCopy(t, tx, 2)
			var sibling *transaction.Outpoint
			if copyFirst {
				sibling = f.Admit(t, copy, false)
			}
			gaspSpend(t, f, o)
			if !copyFirst {
				// Pause here, after the engine output batch and before the
				// identity callback: the durable revocation already exists.
				sibling = gaspInsert(t, f, gaspIdentity, copy)
				for _, member := range []bool{false, true} {
					gaspRequireView(t, eng, member, gaspIdentity, nil, o, sibling)
				}
				body, err := copy.AtomicBEEF(false)
				require.NoError(t, err)
				require.NoError(t, f.Service.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{
					Topic: gaspIdentity, AtomicBEEF: body,
				}))
			}
			for _, member := range []bool{false, true} {
				gaspRequireView(t, eng, member, gaspIdentity, nil, o, sibling)
			}
			// A separate unrevoked primary is withheld independently.
			refused, _, _ := lookups.IdentityServeCertificate(t, 46)
			withheld := f.Admit(t, refused, false)
			f.WithholdMark(t, withheld, `{"code":"not_identity"}`)
			for _, member := range []bool{false, true} {
				gaspRequireView(t, eng, member, gaspIdentity, nil, o, sibling, withheld)
			}
		})
	}
}

func TestIdentityGASPLegacySpend(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	eng := gaspEngine(t, f, true)
	o, _, _ := lookups.IdentityServeCertificate(t, 43)
	sibling := f.Admit(t, lookups.IdentityServeCopy(t, o, 2), false)
	// A v3.10.3 retained spent primary has BEEF but no revelation rows.
	op := &transaction.Outpoint{Txid: *o.TxID()}
	body, err := json.Marshal(map[string]any{"topic": gaspIdentity, "txid": op.Txid.String(), "index": 0, "spent": true})
	require.NoError(t, err)
	key := fmt.Sprintf("ovl3:%s:%s:0", gaspIdentity, op.Txid.String())
	require.NoError(t, f.DB.Put([]byte(key), body, nil))
	beef, err := transaction.NewBeefFromTransaction(o)
	require.NoError(t, err)
	raw, err := beef.Bytes()
	require.NoError(t, err)
	require.NoError(t, f.DB.Put([]byte("beef3:"+op.Txid.String()), raw, nil))
	for _, member := range []bool{false, true} {
		gaspRequireView(t, eng, member, gaspIdentity, nil, sibling)
	}
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	rid, err := f.DB.Get([]byte("lk_identity:v2:rid:"+op.Txid.String()+":0"), nil)
	require.NoError(t, err)
	gone, err := f.DB.Has(append([]byte("lk_identity:v2:rgone:"), rid...), nil)
	require.NoError(t, err)
	require.True(t, gone)
	for _, member := range []bool{false, true} {
		gaspRequireView(t, eng, member, gaspIdentity, nil, sibling)
	}
}

func TestIdentityGASPLatch(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	eng := gaspEngine(t, f, true)
	disabled := gaspEngine(t, f, false)
	tx, _, _ := lookups.IdentityServeCertificate(t, 41)
	op := f.Admit(t, tx, false)
	control := gaspInsert(t, f, gaspControl, overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}}))
	for _, member := range []bool{false, true} {
		for _, candidate := range []*engine.Engine{eng, disabled} {
			gaspRequireView(t, candidate, member, gaspIdentity, nil, op)
			gaspRequireView(t, candidate, member, gaspControl, control)
			ctx := provenance.WithRequester(t.Context(), provenance.RequesterMember)
			page, err := candidate.ProvideForeignSyncResponse(ctx, &gasp.InitialRequest{Limit: 1}, gaspIdentity)
			require.NoError(t, err)
			require.Empty(t, page.UTXOList)
			node, err := candidate.ProvideForeignGASPNode(ctx, op, op, gaspIdentity)
			require.ErrorIs(t, err, engine.ErrNotFound)
			require.Nil(t, node)
		}
	}
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	for _, member := range []bool{false, true} {
		gaspRequireView(t, eng, member, gaspIdentity, op)
		gaspRequireView(t, disabled, member, gaspIdentity, nil, op)
	}
}

func TestIdentityGASPHiddenPagination(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	tx, _, _ := lookups.IdentityServeCertificate(t, 42)
	hidden := f.Admit(t, tx, false)
	gaspSpend(t, f, hidden)
	f.Store.SetClock(func() time.Time { return time.Unix(100, 0) })
	for i := range 300 {
		gaspInsert(t, f, gaspIdentity, lookups.IdentityServeCopy(t, tx, uint64(i+2)))
	}
	f.Store.SetClock(func() time.Time { return time.Unix(101, 0) })
	live, _, _ := lookups.IdentityServeCertificate(t, 44)
	visible := f.Admit(t, live, false)
	oldBound := storage.MemberScanBound
	storage.MemberScanBound = 64
	defer func() { storage.MemberScanBound = oldBound }()

	h := v3engine.NewHandlers(gaspEngine(t, f, true))
	// Drop the item after the engine's boot replay has run.
	require.NoError(t, f.DB.Delete(fmt.Appendf(nil, "lk_identity:item:%s:%d", visible.Txid.String(), visible.Index), nil))
	f.CloseEvidenceLatch()
	for _, member := range []bool{false, true} {
		require.Empty(t, gaspPage(t, h, gaspIdentity, member, identityGASPCursor{}, 1).UTXOList)
	}
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	check := func() {
		for _, member := range []bool{false, true} {
			var cursor identityGASPCursor
			var got []*transaction.Outpoint
			for i := 0; ; i++ {
				require.Less(t, i, 8, "pagination must terminate")
				page := gaspPage(t, h, gaspIdentity, member, cursor, 1)
				for _, output := range page.UTXOList {
					got = append(got, output.Outpoint())
					require.Equal(t, visible, output.Outpoint())
				}
				if page.Resume != nil {
					cursor = *page.Resume
				} else if len(page.UTXOList) != 0 {
					cursor = page.identityGASPCursor
				} else {
					break
				}
			}
			require.Equal(t, []*transaction.Outpoint{visible}, got)
		}
	}
	check()
	converting := false
	f.ConvertLookup(t, func() {
		converting = true
		check()
	})
	require.True(t, converting)
	check()
}

type gaspBufferedStore struct {
	*storage.Storage
	selected func()
}

func (s gaspBufferedStore) FindUTXOsForTopic(ctx context.Context, topic string, since float64, limit uint32, beef bool) ([]*engine.Output, error) {
	out, err := s.Storage.FindUTXOsForTopic(ctx, topic, since, limit, beef)
	s.selected()
	return out, err
}

func (s gaspBufferedStore) ScanMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, beef bool) ([]*engine.Output, *storage.MemberScanResume, error) {
	out, resume, err := s.Storage.ScanMemberUTXOsForTopic(ctx, topic, since, after, limit, beef)
	s.selected()
	return out, resume, err
}

func (s gaspBufferedStore) LoadAncillaryBeef(ctx context.Context, output *engine.Output) error {
	err := s.Storage.LoadAncillaryBeef(ctx, output)
	s.selected()
	return err
}

func TestIdentityGASPTerminal(t *testing.T) {
	for _, member := range []bool{false, true} {
		for _, mode := range []string{"page", "node", "unreadable"} {
			t.Run(fmt.Sprintf("%t/%s", member, mode), func(t *testing.T) {
				f := lookups.NewIdentityServeFixture(t)
				require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
				tx, _, _ := lookups.IdentityServeCertificate(t, 45)
				op := f.Admit(t, tx, false)
				selected := sync.OnceFunc(func() {
					if mode == "unreadable" {
						f.FailSnapshotRead(t, "ovl3:"+gaspIdentity+":"+op.Txid.String()+":0")
						return
					}
					gaspSpend(t, f, op)
				})
				h := v3engine.NewHandlers(engine.NewEngine(&engine.Config{Storage: gaspBufferedStore{f.Store, selected}}))
				switch mode {
				case "page":
					page := gaspPage(t, h, gaspIdentity, member, identityGASPCursor{}, 1)
					require.Empty(t, page.UTXOList)
					if member {
						require.NotNil(t, page.Resume)
						require.Equal(t, op, page.Resume.After)
					} else {
						require.Zero(t, page.Since, "reselection finds an empty topic at the original cursor")
					}
				case "node":
					gaspNode(t, h, gaspIdentity, member, op, op, http.StatusNotFound)
				case "unreadable":
					rec := gaspRequest(t, h, gaspIdentity, member, false, gasp.InitialRequest{Limit: 1})
					require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
					require.NotContains(t, rec.Body.String(), "UTXOList")
				}
			})
		}
	}
}
