package txsource

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// spentFixtureUnspentTxid/spentFixtureSpentOutpoint/spentFixtureSpentTxid
// name the real mainnet outpoints the testdata/*_spend_*.json and
// testdata/*_status_*.json fixtures in this directory were captured from
// live, 2026-11-26: ec62e1ab...:0 was an unspent, freshly mined P2PKH
// output (WhatsOnChain block 977247, 1 confirmation at capture time);
// a6fc3290...:1 was spent by aa5a2747... eight confirmations deep. See the
// comments on bananaBlocksSpend/bitailsOutputStatus in providers_http.go
// for what each provider actually answered.
const (
	spentFixtureUnspentTxid  = "ec62e1ab5cfaa346d29d8014b0c4587177ce20d5351817be914e59259a034674"
	spentFixtureSpentOutTxid = "a6fc3290694b4872fa291b140e49b3f295e7ef0d5e346e084bdb207d165653b2"
	spentFixtureSpendingTxid = "aa5a2747207d1406f755ca5706c474ce3482006b5131d60465bffcff6ffdafc6"
)

// newSpentStubServer serves a single path's body/status for every request,
// regardless of txid/vout — enough to drive SpentStatus's parser from a
// fixture, the same shape as newStubServer but for the single /spend or
// /status path each provider's spentPath builds.
func newSpentStubServer(t *testing.T, status int, body []byte) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestSpentStatus_BananaBlocksLiveFixtures parses BananaBlocks' real
// unspent and spent replies (testdata/bananablocks_spend_*.json).
func TestSpentStatus_BananaBlocksLiveFixtures(t *testing.T) {
	t.Run("unspent", func(t *testing.T) {
		url := newSpentStubServer(t, http.StatusOK, readFixture(t, "bananablocks_spend_unspent.json"))
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, confirmed, err := p.SpentStatus(BananaBlocks, spentFixtureUnspentTxid, 0)
		if err != nil || spent || txid != "" || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want unspent", spent, txid, confirmed, err)
		}
	})
	t.Run("spent", func(t *testing.T) {
		url := newSpentStubServer(t, http.StatusOK, readFixture(t, "bananablocks_spend_spent.json"))
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, confirmed, err := p.SpentStatus(BananaBlocks, spentFixtureSpentOutTxid, 1)
		if err != nil || !spent || txid != spentFixtureSpendingTxid || !confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want the fixture's spend", spent, txid, confirmed, err)
		}
	})
	t.Run("not found is unusable, not unspent", func(t *testing.T) {
		url := newSpentStubServer(t, http.StatusNotFound, []byte(`{"error":"Transaction not found"}`))
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, _, _, err := p.SpentStatus(BananaBlocks, spentFixtureUnspentTxid, 0)
		if err == nil || spent {
			t.Fatalf("a 404 must be an error, not an unspent answer: spent=%v err=%v", spent, err)
		}
	})
}

// TestSpentStatus_BitailsLiveFixtures parses Bitails' real exists/unspent
// reply, and shows its "unknown" reply (what it answers for a spent output
// too — see the type doc) is refused as unusable rather than guessed at
// either way.
func TestSpentStatus_BitailsLiveFixtures(t *testing.T) {
	t.Run("unspent", func(t *testing.T) {
		url := newSpentStubServer(t, http.StatusOK, readFixture(t, "bitails_status_unspent.json"))
		p, err := NewProviders([]string{Bitails}, URLOverrides{Bitails: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, confirmed, err := p.SpentStatus(Bitails, spentFixtureUnspentTxid, 0)
		if err != nil || spent || txid != "" || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want unspent", spent, txid, confirmed, err)
		}
	})
	t.Run("unknown never reports spent", func(t *testing.T) {
		url := newSpentStubServer(t, http.StatusOK, readFixture(t, "bitails_status_unknown.json"))
		p, err := NewProviders([]string{Bitails}, URLOverrides{Bitails: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, _, err := p.SpentStatus(Bitails, spentFixtureSpentOutTxid, 1)
		if err == nil || spent || txid != "" {
			t.Fatalf("got spent=%v txid=%q err=%v, want an error and never spent=true", spent, txid, err)
		}
	})
}

// TestSpentStatus_WhatsOnChainLiveFixtures parses WhatsOnChain's real
// unspent (404) and spent (200) replies for GET /tx/{txid}/{vout}/spent.
// The 200 body's shape matches internal/spendwatch's own inline fixtures
// for its separate built-in client (woc.go) — same fields, same confirmed
// rule — confirmed live 2026-11-26.
func TestSpentStatus_WhatsOnChainLiveFixtures(t *testing.T) {
	t.Run("unspent", func(t *testing.T) {
		url := newSpentStubServer(t, http.StatusNotFound, []byte(`{"error":"Transaction not found"}`))
		p, err := NewProviders([]string{WhatsOnChain}, URLOverrides{WhatsOnChain: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, confirmed, err := p.SpentStatus(WhatsOnChain, spentFixtureUnspentTxid, 0)
		if err != nil || spent || txid != "" || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want a 404 parsed as unspent", spent, txid, confirmed, err)
		}
	})
	t.Run("spent, confirmed", func(t *testing.T) {
		body := []byte(`{"txid":"` + spentFixtureSpendingTxid + `","vin":0,"status":"confirmed"}`)
		url := newSpentStubServer(t, http.StatusOK, body)
		p, err := NewProviders([]string{WhatsOnChain}, URLOverrides{WhatsOnChain: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, confirmed, err := p.SpentStatus(WhatsOnChain, spentFixtureSpentOutTxid, 1)
		if err != nil || !spent || txid != spentFixtureSpendingTxid || !confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want the fixture's spend", spent, txid, confirmed, err)
		}
	})
	t.Run("spent, unconfirmed", func(t *testing.T) {
		body := []byte(`{"txid":"` + spentFixtureSpendingTxid + `","vin":0,"status":"unconfirmed"}`)
		url := newSpentStubServer(t, http.StatusOK, body)
		p, err := NewProviders([]string{WhatsOnChain}, URLOverrides{WhatsOnChain: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		spent, txid, confirmed, err := p.SpentStatus(WhatsOnChain, spentFixtureSpentOutTxid, 1)
		if err != nil || !spent || txid != spentFixtureSpendingTxid || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want spent but not yet confirmed", spent, txid, confirmed, err)
		}
	})
}

// TestSpentStatus_WhatsOnChainSharesFetchRawTxsGate proves WhatsOnChain's
// spent-status call is paced by the exact same gate FetchRawTx already
// uses for it, matching BananaBlocks/Bitails (see
// TestSpentStatus_SharesFetchRawTxsGate).
func TestSpentStatus_WhatsOnChainSharesFetchRawTxsGate(t *testing.T) {
	raw := []byte{0x01, 0x02, 0x03}
	txid := realTxid(raw)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"txid":"` + spentFixtureSpendingTxid + `","vin":0,"status":"confirmed"}`))
	}))
	t.Cleanup(srv.Close)

	p, err := NewProviders([]string{WhatsOnChain}, URLOverrides{WhatsOnChain: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.clients[0].gate.rateLimited(time.Hour)

	if _, _, err := p.FetchRawTx(txid); err == nil {
		t.Fatal("expected the cooled-down gate to refuse the raw-tx fetch")
	}
	spent, _, _, err := p.SpentStatus(WhatsOnChain, spentFixtureUnspentTxid, 0)
	if err == nil || spent {
		t.Fatalf("SpentStatus must be refused by the same cool-down: spent=%v err=%v", spent, err)
	}
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("a gate refusal must surface as the bare ErrMiss, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("the cooled-down gate must have refused the request before any HTTP call: %d calls", calls)
	}
}

// TestSpentStatus_SharesFetchRawTxsGate proves SpentStatus is paced by the
// exact same per-provider gate FetchRawTx already uses — not a second
// limiter: exhausting the gate via one call blocks the other.
func TestSpentStatus_SharesFetchRawTxsGate(t *testing.T) {
	raw := []byte{0x01, 0x02, 0x03}
	txid := realTxid(raw)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(readFixture(t, "bananablocks_spend_unspent.json"))
	}))
	t.Cleanup(srv.Close)

	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Force the one configured client's gate into a long cool-down via a
	// simulated 429 on a raw-tx fetch, the same gate.rateLimited call path
	// fetchRaw/fetchProof already use.
	p.clients[0].gate.rateLimited(time.Hour)

	if _, _, err := p.FetchRawTx(txid); err == nil {
		t.Fatal("expected the cooled-down gate to refuse the raw-tx fetch")
	}
	spent, _, _, err := p.SpentStatus(BananaBlocks, spentFixtureUnspentTxid, 0)
	if err == nil || spent {
		t.Fatalf("SpentStatus must be refused by the same cool-down: spent=%v err=%v", spent, err)
	}
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("a gate refusal must surface as the bare ErrMiss, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("the cooled-down gate must have refused the request before any HTTP call: %d calls", calls)
	}
}
