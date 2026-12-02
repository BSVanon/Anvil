package v3engine

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

var errUnmarkedPublicStorageRead = errors.New("public GASP storage read lacked requester marker")

type requesterMarkerSpy struct {
	engine.Storage
	output *engine.Output
	reads  int
}

func (s *requesterMarkerSpy) check(ctx context.Context) error {
	s.reads++
	requester, ok := provenance.RequesterFrom(ctx)
	if !ok || requester != provenance.RequesterPublic {
		return errUnmarkedPublicStorageRead
	}
	return nil
}

func (s *requesterMarkerSpy) FindUTXOsForTopic(ctx context.Context, _ string, _ float64, _ uint32, _ bool) ([]*engine.Output, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	return []*engine.Output{}, nil
}

func (s *requesterMarkerSpy) FindOutput(ctx context.Context, _ *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	return s.output, nil
}

func (s *requesterMarkerSpy) LoadAncillaryBeef(ctx context.Context, _ *engine.Output) error {
	return s.check(ctx)
}

func TestPublicGASPHandlersMarkEveryStorageRead(t *testing.T) {
	spy := &requesterMarkerSpy{}
	handlers := NewHandlers(&engine.Engine{Storage: spy})

	syncReq := httptest.NewRequest(http.MethodPost, "/requestSyncResponse", bytes.NewBufferString(`{"version":1,"since":0,"limit":1}`))
	syncReq.Header.Set("X-BSV-Topic", "tm_test")
	syncResp := httptest.NewRecorder()
	handlers.RequestSyncResponse(syncResp, syncReq)
	if syncResp.Code != http.StatusOK || spy.reads != 1 {
		t.Fatalf("sync status=%d reads=%d body=%s", syncResp.Code, spy.reads, syncResp.Body.String())
	}

	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{0x51})})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	txid := tx.TxID()
	spy.output = &engine.Output{
		Outpoint: transaction.Outpoint{Txid: *txid, Index: 0},
		Topic:    "tm_test",
		Beef:     beef,
	}
	body := `{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`
	nodeReq := httptest.NewRequest(http.MethodPost, "/requestForeignGASPNode", bytes.NewBufferString(body))
	nodeReq.Header.Set("X-BSV-Topic", "tm_test")
	nodeResp := httptest.NewRecorder()
	handlers.RequestForeignGASPNode(nodeResp, nodeReq)
	if nodeResp.Code != http.StatusOK || spy.reads != 3 {
		t.Fatalf("node status=%d reads=%d body=%s", nodeResp.Code, spy.reads, nodeResp.Body.String())
	}
}

func TestPublicGASPChildCannotFetchProtectedParent(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)

	parent := minedGASPTestTx(1)
	parentBeef, err := transaction.NewBeefFromTransaction(parent)
	if err != nil {
		t.Fatal(err)
	}
	parentID := parent.TxID()
	if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_test", parentID, []uint32{0}, nil, parentBeef, nil); err != nil {
		t.Fatal(err)
	}

	child := transaction.NewTransaction()
	child.AddInput(&transaction.TransactionInput{SourceTXID: parentID, SourceTxOutIndex: 0, SequenceNumber: transaction.DefaultSequenceNumber})
	child.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})})
	markGASPTestTxMined(child, 2)
	childBeef, err := transaction.NewBeefFromTransaction(child)
	if err != nil {
		t.Fatal(err)
	}
	childID := child.TxID()
	parentOutpoint := &transaction.Outpoint{Txid: *parentID, Index: 0}
	if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressPublic), "tm_test", childID, []uint32{0}, []*transaction.Outpoint{parentOutpoint}, childBeef, nil); err != nil {
		t.Fatal(err)
	}

	handlers := NewHandlers(&engine.Engine{Storage: store})
	request := func(txid string) *httptest.ResponseRecorder {
		body := `{"graphID":"` + childID.String() + `.0","txid":"` + txid + `","outputIndex":0,"metadata":false}`
		req := httptest.NewRequest(http.MethodPost, "/requestForeignGASPNode", bytes.NewBufferString(body))
		req.Header.Set("X-BSV-Topic", "tm_test")
		resp := httptest.NewRecorder()
		handlers.RequestForeignGASPNode(resp, req)
		return resp
	}
	if resp := request(childID.String()); resp.Code != http.StatusOK {
		t.Fatalf("public child status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := request(parentID.String()); resp.Code != http.StatusNotFound {
		t.Fatalf("protected parent status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func minedGASPTestTx(height uint32) *transaction.Transaction {
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})})
	markGASPTestTxMined(tx, height)
	return tx
}

func markGASPTestTxMined(tx *transaction.Transaction, height uint32) {
	truth := true
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{
		Offset: 0,
		Hash:   tx.TxID(),
		Txid:   &truth,
	}}})
}
