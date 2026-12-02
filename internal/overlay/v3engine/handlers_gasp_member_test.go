package v3engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type memberRequesterSpy struct {
	engine.Storage
	reads int
}

func (s *memberRequesterSpy) check(ctx context.Context) error {
	s.reads++
	requester, ok := provenance.RequesterFrom(ctx)
	if !ok || requester != provenance.RequesterMember {
		return errUnmarkedPublicStorageRead
	}
	return nil
}

func (s *memberRequesterSpy) FindUTXOsForTopic(ctx context.Context, _ string, _ float64, _ uint32, _ bool) ([]*engine.Output, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	return []*engine.Output{}, nil
}

func (s *memberRequesterSpy) FindMemberUTXOsForTopic(ctx context.Context, _ string, _ float64, _ *transaction.Outpoint, _ uint32, _ bool) ([]*engine.Output, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	return []*engine.Output{}, nil
}

func (s *memberRequesterSpy) FindOutput(ctx context.Context, _ *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	return nil, engine.ErrNotFound
}

func (s *memberRequesterSpy) GASPNodeSize(context.Context, *chainhash.Hash) (int64, int64, error) {
	return 0, 0, nil
}

func TestMemberGASPHandlersMarkBothEngineReads(t *testing.T) {
	spy := &memberRequesterSpy{}
	handlers := NewHandlers(&engine.Engine{Storage: spy})

	syncReq := httptest.NewRequest(http.MethodPost, "/member/requestSyncResponse", bytes.NewBufferString(`{"version":1,"since":0,"limit":1}`))
	syncReq.Header.Set("X-BSV-Topic", "tm_test")
	syncResp := httptest.NewRecorder()
	handlers.MemberRequestSyncResponse(syncResp, syncReq)
	if syncResp.Code != http.StatusOK || spy.reads != 1 {
		t.Fatalf("sync status=%d reads=%d body=%s", syncResp.Code, spy.reads, syncResp.Body.String())
	}

	txid := transaction.NewTransaction().TxID()
	body := `{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`
	nodeReq := httptest.NewRequest(http.MethodPost, "/member/requestForeignGASPNode", bytes.NewBufferString(body))
	nodeReq.Header.Set("X-BSV-Topic", "tm_test")
	nodeResp := httptest.NewRecorder()
	handlers.MemberRequestForeignGASPNode(nodeResp, nodeReq)
	if nodeResp.Code != http.StatusNotFound || spy.reads != 2 {
		t.Fatalf("node status=%d reads=%d body=%s", nodeResp.Code, spy.reads, nodeResp.Body.String())
	}
}
