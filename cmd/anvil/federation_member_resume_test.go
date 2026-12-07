package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// resumeMemberClient answers the member list with empty pages that each carry
// a resume position, as a node does when its scan bound ends a page inside a
// long run of spent index entries, then a final page with none.
type resumeMemberClient struct {
	mu      sync.Mutex
	pages   int
	afters  []*transaction.Outpoint
	resumes []transaction.Outpoint
}

func (c *resumeMemberClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path != "/member/requestSyncResponse" {
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
	var in memberSyncWireRequest
	_ = json.NewDecoder(request.Body).Decode(&in)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.afters = append(c.afters, in.After)
	wire := memberSyncWireResponse{Since: in.Since}
	if c.pages < len(c.resumes) {
		wire.Resume = &memberSyncWireResume{Since: float64(c.pages + 1), After: c.resumes[c.pages]}
	}
	c.pages++
	body, _ := json.Marshal(wire)
	return fixedSyncResponse(request, http.StatusOK, string(body))
}

type memoryMemberCursors struct {
	score float64
	after *transaction.Outpoint
	saves int
}

func (m *memoryMemberCursors) GetMemberSyncCursor(context.Context, string, string) (float64, *transaction.Outpoint, error) {
	return m.score, m.after, nil
}

func (m *memoryMemberCursors) UpdateMemberSyncCursor(_ context.Context, _, _ string, score float64, after *transaction.Outpoint) error {
	m.score, m.after = score, after
	m.saves++
	return nil
}

// A page the serving node ended at its scan bound carries no items but does
// carry a resume position. The client stores it, asks again from it, and
// finishes when a page has none, so a long spent run never stalls the cursor.
func TestMemberSyncAdvancesPastAScanBoundedEmptyPage(t *testing.T) {
	eng, _ := newMemberPageEngine(t, transaction.NewTransaction(), []uint32{0})
	client := &resumeMemberClient{resumes: []transaction.Outpoint{
		{Txid: chainhash.HashH([]byte("r1")), Index: 1},
		{Txid: chainhash.HashH([]byte("r2")), Index: 2},
	}}
	cursors := &memoryMemberCursors{}
	got, err := syncMemberGASPPages(t.Context(), eng, memberSyncTestTopic, "peer", "http://member.invalid/member", 1,
		memberSyncCursor{}, client, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, cursors)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if client.pages != 3 || cursors.saves != 2 {
		t.Fatalf("pages = %d saves = %d, want 3 and 2", client.pages, cursors.saves)
	}
	if got.After == nil || *got.After != client.resumes[1] || got.Score != 2 {
		t.Fatalf("final cursor = %+v, want the second resume", got)
	}
	if client.afters[1] == nil || *client.afters[1] != client.resumes[0] || *client.afters[2] != client.resumes[1] {
		t.Fatalf("asked from %v, want each resume in turn", client.afters)
	}
}
