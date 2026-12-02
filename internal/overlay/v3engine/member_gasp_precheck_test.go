package v3engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type nodeSizePrecheckStorage struct {
	engine.Storage
	rawBytes int64
	sizeErr  error
	reads    atomic.Int64
}

func (s *nodeSizePrecheckStorage) GASPNodeSize(context.Context, *chainhash.Hash) (int64, int64, error) {
	return s.rawBytes, 0, s.sizeErr
}

func TestMissingMemberNodeSizeIsSignedTransientAndWarnsOnce(t *testing.T) {
	storage := &nodeSizePrecheckStorage{sizeErr: errors.New("missing")}
	guard := routeguard.New(32<<20, 4, 4, time.Millisecond)
	var logs strings.Builder
	handlers := NewHandlers(&engine.Engine{Storage: storage})
	handlers.Guard = guard
	handlers.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	txid := transaction.NewTransaction().TxID()
	body := []byte(`{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`)
	for i := 0; i < 2; i++ {
		ticketRequest := httptest.NewRequest(http.MethodPost, "/member/requestForeignGASPNode", nil)
		ticket, err := guard.Begin(httptest.NewRecorder(), ticketRequest, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ticket.ReadBody(httptest.NewRecorder(), ticketRequest, routeguard.GASPRoute); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/member/requestForeignGASPNode", bytes.NewReader(body))
		request.Header.Set("X-BSV-Topic", "tm_precheck")
		request = request.WithContext(routeguard.WithResponseTicket(request.Context(), ticket))
		response := httptest.NewRecorder()
		handlers.MemberRequestForeignGASPNode(response, request)
		if response.Code != MemberGASPNodeSizeUnavailableStatus {
			t.Fatalf("missing size response = %d %q, want %d", response.Code, response.Body.String(), MemberGASPNodeSizeUnavailableStatus)
		}
		if got := storage.reads.Load(); got != 0 {
			t.Fatalf("storage hydration ran %d times", got)
		}
		_, _ = io.Copy(io.Discard, response.Result().Body)
		ticket.Close()
	}
	if count := strings.Count(logs.String(), "size metadata unavailable"); count != 1 {
		t.Fatalf("missing-size warnings = %d: %s", count, logs.String())
	}
}

func (s *nodeSizePrecheckStorage) FindOutput(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error) {
	s.reads.Add(1)
	return nil, engine.ErrNotFound
}

func TestOversizeMemberNodeIsRefusedBeforeStorageHydration(t *testing.T) {
	storage := &nodeSizePrecheckStorage{rawBytes: MaxMemberGASPNodeResponseBytes}
	guard := routeguard.New(32<<20, 4, 4, time.Millisecond)
	ticketRequest := httptest.NewRequest(http.MethodPost, "/member/requestForeignGASPNode", nil)
	ticket, err := guard.Begin(httptest.NewRecorder(), ticketRequest, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Close()
	if _, err := ticket.ReadBody(httptest.NewRecorder(), ticketRequest, routeguard.GASPRoute); err != nil {
		t.Fatal(err)
	}

	txid := transaction.NewTransaction().TxID()
	body := []byte(`{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`)
	request := httptest.NewRequest(http.MethodPost, "/member/requestForeignGASPNode", bytes.NewReader(body))
	request.Header.Set("X-BSV-Topic", "tm_precheck")
	request = request.WithContext(routeguard.WithResponseTicket(request.Context(), ticket))
	response := httptest.NewRecorder()
	handlers := NewHandlers(&engine.Engine{Storage: storage})
	handlers.Guard = guard
	handlers.MemberRequestForeignGASPNode(response, request)

	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("oversize response = %d %q, want signed-path 422", response.Code, response.Body.String())
	}
	if got := storage.reads.Load(); got != 0 {
		t.Fatalf("storage hydration ran %d times before oversize refusal", got)
	}
	if got := ticket.Reserved(); got <= 0 || got > 1<<20 {
		t.Fatalf("oversize refusal reservation = %d, want a bounded signed refusal", got)
	}
}
