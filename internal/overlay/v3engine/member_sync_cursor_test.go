package v3engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type memberCursorStorageSpy struct {
	engine.Storage
	after *transaction.Outpoint
	items []*engine.Output
}

func (s *memberCursorStorageSpy) FindMemberUTXOsForTopic(_ context.Context, _ string, _ float64, after *transaction.Outpoint, _ uint32, _ bool) ([]*engine.Output, error) {
	s.after = after
	return s.items, nil
}

func TestMemberSyncRouteCarriesAndReturnsScoreOutpointCursor(t *testing.T) {
	beforeHash := chainhash.DoubleHashH([]byte("before"))
	lastHash := chainhash.DoubleHashH([]byte("last"))
	before := &transaction.Outpoint{Txid: beforeHash, Index: 2}
	last := transaction.Outpoint{Txid: lastHash, Index: 4}
	store := &memberCursorStorageSpy{items: []*engine.Output{{Outpoint: last, Score: 12}}}
	h := NewHandlers(&engine.Engine{Storage: store})
	body := `{"version":1,"since":10,"after":"` + before.String() + `","limit":1000}`
	req := httptest.NewRequest(http.MethodPost, "/member/requestSyncResponse", bytes.NewBufferString(body))
	req.Header.Set("X-BSV-Topic", "tm_cursor")
	rec := httptest.NewRecorder()
	h.MemberRequestSyncResponse(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if store.after == nil || !store.after.Equal(before) {
		t.Fatalf("storage after = %v, want %v", store.after, before)
	}
	want := `{"UTXOList":[{"txid":"` + last.Txid.String() + `","outputIndex":4,"score":12}],"since":12,"after":"` + last.String() + `"}`
	if got := rec.Body.String(); got != want {
		t.Fatalf("member wire = %s, want %s", got, want)
	}
}

func TestCanonicalSyncRouteWireRemainsUnchanged(t *testing.T) {
	store := &recordingSyncLimitStorage{}
	h := NewHandlers(engine.NewEngine(&engine.Config{Storage: store}))
	req := httptest.NewRequest(http.MethodPost, "/requestSyncResponse", bytes.NewBufferString(`{"version":1,"since":7,"limit":1}`))
	req.Header.Set("X-BSV-Topic", "tm_cursor")
	rec := httptest.NewRecorder()
	h.RequestSyncResponse(rec, req)
	if got, want := rec.Body.String(), `{"UTXOList":[],"since":7}`; got != want {
		t.Fatalf("canonical wire = %q, want base wire %q", got, want)
	}
}

type memberScanSpy struct {
	memberCursorStorageSpy
	resume *anvilstorage.MemberScanResume
}

func (s *memberScanSpy) ScanMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, include bool) ([]*engine.Output, *anvilstorage.MemberScanResume, error) {
	items, err := s.FindMemberUTXOsForTopic(ctx, topic, since, after, limit, include)
	return items, s.resume, err
}

// A listing the scan bound ended carries its resume position on the wire, and
// only then.
func TestMemberSyncRouteReturnsTheScanResumeWhenTheBoundEndedThePage(t *testing.T) {
	resumeAt := transaction.Outpoint{Txid: chainhash.DoubleHashH([]byte("resume")), Index: 7}
	for _, withResume := range []bool{true, false} {
		spy := &memberScanSpy{}
		if withResume {
			spy.resume = &anvilstorage.MemberScanResume{Score: 33, After: resumeAt}
		}
		h := NewHandlers(&engine.Engine{Storage: spy})
		req := httptest.NewRequest(http.MethodPost, "/member/requestSyncResponse", bytes.NewBufferString(`{"version":1,"since":10,"limit":10}`))
		req.Header.Set("X-BSV-Topic", "tm_cursor")
		rec := httptest.NewRecorder()
		h.MemberRequestSyncResponse(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		want := `{"UTXOList":[],"since":10}`
		if withResume {
			want = `{"UTXOList":[],"since":10,"resume":{"since":33,"after":"` + resumeAt.String() + `"}}`
		}
		if got := rec.Body.String(); got != want {
			t.Fatalf("withResume=%v wire = %s, want %s", withResume, got, want)
		}
	}
}
