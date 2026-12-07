package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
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

type cyclingResumeClient struct {
	mu    sync.Mutex
	pages int
}

func (c *cyclingResumeClient) Do(request *http.Request) (*http.Response, error) {
	var in memberSyncWireRequest
	_ = json.NewDecoder(request.Body).Decode(&in)
	c.mu.Lock()
	c.pages++
	n := c.pages
	c.mu.Unlock()
	a := transaction.Outpoint{Txid: chainhash.HashH([]byte("a")), Index: 1}
	b := transaction.Outpoint{Txid: chainhash.HashH([]byte("b")), Index: 2}
	wire := memberSyncWireResponse{Since: in.Since}
	if n%2 == 1 {
		wire.Resume = &memberSyncWireResume{Since: 500, After: a}
	} else {
		wire.Resume = &memberSyncWireResume{Since: 5, After: b}
	}
	body, _ := json.Marshal(wire)
	return fixedSyncResponse(request, http.StatusOK, string(body))
}

// A peer whose resume goes backward or cycles ends its own pull at once, with
// the bad cursor unsaved, and its pair backs off.
func TestMemberSyncRefusesACursorThatDoesNotMoveForward(t *testing.T) {
	eng, _ := newMemberPageEngine(t, transaction.NewTransaction(), []uint32{0})
	client := &cyclingResumeClient{}
	cursors := &memoryMemberCursors{}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// A pull that kept accepting the cycle would run until this ends.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	skipped, err := runBackedOffGASPPull(ctx, backoff, logger, "peer", memberSyncTestTopic, func() (bool, error) {
		_, err := syncMemberGASPPages(ctx, eng, memberSyncTestTopic, "peer", "http://member.invalid/member", 1,
			memberSyncCursor{Score: 100}, client, logger, nil, cursors)
		return false, err
	})
	if skipped || !errors.Is(err, errMemberCursorNotAdvancing) {
		t.Fatalf("skipped=%v err=%v, want the non-advancing cursor refused", skipped, err)
	}
	if client.pages != 2 || cursors.saves != 1 || cursors.score != 500 {
		t.Fatalf("pages=%d saves=%d score=%v: want the forward resume saved once and the backward one refused", client.pages, cursors.saves, cursors.score)
	}
	if backoff.Allow("peer", memberSyncTestTopic) {
		t.Fatal("the pair is not backing off")
	}
}

// The comparison is the serving node's key order: score, then the txid as its
// display string, then the output index as a decimal string (so 10 sorts
// before 9).
func TestMemberCursorLaterThanFollowsTheStorageKeyOrder(t *testing.T) {
	lo, hi := chainhash.HashH([]byte("1")), chainhash.HashH([]byte("2"))
	if lo.String() > hi.String() {
		lo, hi = hi, lo
	}
	at := func(score float64, h chainhash.Hash, index uint32) memberSyncCursor {
		return memberSyncCursor{Score: score, After: &transaction.Outpoint{Txid: h, Index: index}}
	}
	for _, test := range []struct {
		name        string
		later, base memberSyncCursor
		want        bool
	}{
		{"higher score", at(2, lo, 0), at(1, hi, 9), true},
		{"lower score", at(1, hi, 9), at(2, lo, 0), false},
		{"same score, later txid", at(1, hi, 0), at(1, lo, 0), true},
		{"same score, earlier txid", at(1, lo, 0), at(1, hi, 0), false},
		{"same outpoint", at(1, lo, 3), at(1, lo, 3), false},
		{"index compares as a decimal string", at(1, lo, 9), at(1, lo, 10), true},
		{"index 10 is before 9", at(1, lo, 10), at(1, lo, 9), false},
		{"no outpoint is before every entry at its score", at(1, lo, 0), memberSyncCursor{Score: 1}, true},
		{"nothing is before no outpoint at the same score", memberSyncCursor{Score: 1}, memberSyncCursor{Score: 1}, false},
		{"no outpoint at a higher score", memberSyncCursor{Score: 2}, at(1, hi, 0), true},
		{"negative score", memberSyncCursor{Score: -1, After: at(0, lo, 0).After}, memberSyncCursor{}, false},
	} {
		if got := test.later.laterThan(test.base); got != test.want {
			t.Errorf("%s: laterThan = %v, want %v", test.name, got, test.want)
		}
	}
}
