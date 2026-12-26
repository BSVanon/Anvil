package txsource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// spentFixtureUnspentTxid/spentFixtureSpentOutpoint/spentFixtureSpentTxid
// name the real mainnet outpoints the testdata/bananablocks_spend_*.json
// and testdata/bitails_status_*.json fixtures in this directory were
// captured from live, 2026-11-26: ec62e1ab...:0 was an unspent, freshly
// mined P2PKH output (WhatsOnChain block 977247, 1 confirmation at capture
// time); a6fc3290...:1 was spent by aa5a2747... eight confirmations deep.
// See the comments on bananaBlocksSpend/bitailsOutputStatus in spent.go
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

// spentStatusFrom asks a one-provider Providers, backed by a stub serving
// status/body, about txid:vout.
func spentStatusFrom(t *testing.T, name string, status int, body []byte, txid string, vout uint32) (bool, string, bool, error) {
	t.Helper()
	url := newSpentStubServer(t, status, body)
	p, err := NewProviders([]string{name}, overrideFor(name, url), nil)
	if err != nil {
		t.Fatal(err)
	}
	return p.SpentStatus(context.Background(), name, txid, vout)
}

func overrideFor(name, url string) URLOverrides {
	switch name {
	case WhatsOnChain:
		return URLOverrides{WhatsOnChain: url}
	case BananaBlocks:
		return URLOverrides{BananaBlocks: url}
	default:
		return URLOverrides{Bitails: url}
	}
}

// TestSpentStatus_BananaBlocksLiveFixtures parses BananaBlocks' real
// unspent and spent replies (testdata/bananablocks_spend_*.json). A spend
// is never reported confirmed: what spendScope means is undocumented, so a
// BananaBlocks spend is cached only for the unspent TTL.
func TestSpentStatus_BananaBlocksLiveFixtures(t *testing.T) {
	t.Run("unspent", func(t *testing.T) {
		spent, txid, confirmed, err := spentStatusFrom(t, BananaBlocks, http.StatusOK,
			readFixture(t, "bananablocks_spend_unspent.json"), spentFixtureUnspentTxid, 0)
		if err != nil || spent || txid != "" || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want unspent", spent, txid, confirmed, err)
		}
	})
	t.Run("spent, never confirmed", func(t *testing.T) {
		spent, txid, confirmed, err := spentStatusFrom(t, BananaBlocks, http.StatusOK,
			readFixture(t, "bananablocks_spend_spent.json"), spentFixtureSpentOutTxid, 1)
		if err != nil || !spent || txid != spentFixtureSpendingTxid || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want the fixture's spend, not confirmed", spent, txid, confirmed, err)
		}
	})
	t.Run("not found is unusable, not unspent", func(t *testing.T) {
		spent, _, _, err := spentStatusFrom(t, BananaBlocks, http.StatusNotFound,
			[]byte(`{"error":"Transaction not found"}`), spentFixtureUnspentTxid, 0)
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
		spent, txid, confirmed, err := spentStatusFrom(t, Bitails, http.StatusOK,
			readFixture(t, "bitails_status_unspent.json"), spentFixtureUnspentTxid, 0)
		if err != nil || spent || txid != "" || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want unspent", spent, txid, confirmed, err)
		}
	})
	t.Run("unknown never reports spent", func(t *testing.T) {
		spent, txid, _, err := spentStatusFrom(t, Bitails, http.StatusOK,
			readFixture(t, "bitails_status_unknown.json"), spentFixtureSpentOutTxid, 1)
		if err == nil || spent || txid != "" {
			t.Fatalf("got spent=%v txid=%q err=%v, want an error and never spent=true", spent, txid, err)
		}
	})
}

// TestBitailsCannotConfirmIsOnlyTheDocumentedUnknown: only the documented
// "unknown" reply for the outpoint (no spent field) is CannotConfirm. A reply
// for the outpoint with no status, another status, or "unknown" with a spent
// field fails the same way, with the same text, but is not CannotConfirm.
func TestBitailsCannotConfirmIsOnlyTheDocumentedUnknown(t *testing.T) {
	id := spentFixtureSpentOutTxid
	for _, c := range []struct {
		name, body string
		cannot     bool
	}{
		{"documented unknown", string(readFixture(t, "bitails_status_unknown.json")), true},
		{"no status", `{"txid":"` + id + `","index":1}`, false},
		{"unexpected status", `{"txid":"` + id + `","index":1,"status":"pruned"}`, false},
		{"exists without spent", `{"txid":"` + id + `","index":1,"status":"exists"}`, false},
		{"unknown with spent", `{"txid":"` + id + `","index":1,"status":"unknown","spent":true}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			spent, txid, _, err := spentStatusFrom(t, Bitails, http.StatusOK, []byte(c.body), id, 1)
			if err == nil || spent || txid != "" || CannotConfirm(err) != c.cannot {
				t.Fatalf("got spent=%v txid=%q err=%v (cannot confirm %t), want an error, cannot confirm %t",
					spent, txid, err, CannotConfirm(err), c.cannot)
			}
			if !strings.Contains(err.Error(), "provider's output status does not usably confirm either way") {
				t.Fatalf("error text changed: %v", err)
			}
		})
	}
}

// TestSpentStatus_WhatsOnChainFixtures parses WhatsOnChain's unspent (404)
// and spent (200) replies for GET /tx/{txid}/{vout}/spent. The 200 bodies
// (testdata/whatsonchain_spent_*.json) are not live captures: they use the
// shape internal/spendwatch's tests have always fed its built-in
// WhatsOnChain client ({"txid","vin","status"}), with the spender
// BananaBlocks' live capture names for the same outpoint. Both clients
// parse them with the one ParseWhatsOnChainSpent.
func TestSpentStatus_WhatsOnChainFixtures(t *testing.T) {
	t.Run("unspent", func(t *testing.T) {
		spent, txid, confirmed, err := spentStatusFrom(t, WhatsOnChain, http.StatusNotFound,
			[]byte(`{"error":"Transaction not found"}`), spentFixtureUnspentTxid, 0)
		if err != nil || spent || txid != "" || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want a 404 parsed as unspent", spent, txid, confirmed, err)
		}
	})
	t.Run("spent, confirmed", func(t *testing.T) {
		spent, txid, confirmed, err := spentStatusFrom(t, WhatsOnChain, http.StatusOK,
			readFixture(t, "whatsonchain_spent_confirmed.json"), spentFixtureSpentOutTxid, 1)
		if err != nil || !spent || txid != spentFixtureSpendingTxid || !confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want the fixture's spend", spent, txid, confirmed, err)
		}
	})
	t.Run("spent, unconfirmed", func(t *testing.T) {
		spent, txid, confirmed, err := spentStatusFrom(t, WhatsOnChain, http.StatusOK,
			readFixture(t, "whatsonchain_spent_unconfirmed.json"), spentFixtureSpentOutTxid, 1)
		if err != nil || !spent || txid != spentFixtureSpendingTxid || confirmed {
			t.Fatalf("got spent=%v txid=%q confirmed=%v err=%v, want spent but not yet confirmed", spent, txid, confirmed, err)
		}
	})
}

// TestParseWhatsOnChainSpent_OneTxidCaseRule pins the single rule both
// WhatsOnChain clients now share: a spender txid is lowercased, then must
// be 64 lowercase hex characters; anything else is an error.
func TestParseWhatsOnChainSpent_OneTxidCaseRule(t *testing.T) {
	upper := []byte(`{"txid":"AA5A2747207D1406F755CA5706C474CE3482006B5131D60465BFFCFF6FFDAFC6","vin":0,"status":"confirmed"}`)
	got, confirmed, err := ParseWhatsOnChainSpent(upper)
	if err != nil || got != spentFixtureSpendingTxid || !confirmed {
		t.Fatalf("got %q confirmed=%v err=%v, want the lowercased spender", got, confirmed, err)
	}
	for _, body := range []string{`{}`, `{"txid":"xyz","status":"confirmed"}`, `not json`} {
		if got, _, err := ParseWhatsOnChainSpent([]byte(body)); err == nil {
			t.Errorf("%s: got %q, want an error", body, got)
		}
	}
}

// TestSpentStatus_StrictParsersRefuseNonAnswers: a 200 reply that is not
// a usable answer for the outpoint asked about is an error — so the caller
// asks its next provider — never an "unspent". These are the bodies the
// cold review found BananaBlocks' first parser accepting as unspent: an
// empty object, an error object, and a well-formed reply for another
// outpoint (another txid, vout 7). Bitails gets the same echo check.
func TestSpentStatus_StrictParsersRefuseNonAnswers(t *testing.T) {
	other := spentFixtureSpendingTxid
	cases := []struct {
		name, provider, body string
		vout                 uint32
	}{
		{"bananablocks empty object", BananaBlocks, `{}`, 0},
		{"bananablocks error object", BananaBlocks, `{"error":"something went wrong"}`, 0},
		{"bananablocks another outpoint", BananaBlocks, `{"spent":false,"txid":"` + other + `","vout":7}`, 0},
		{"bananablocks same txid, another vout", BananaBlocks, `{"spent":false,"txid":"` + spentFixtureUnspentTxid + `","vout":7}`, 0},
		{"bananablocks no vout", BananaBlocks, `{"spent":false,"txid":"` + spentFixtureUnspentTxid + `"}`, 0},
		{"bananablocks spent without spender", BananaBlocks, `{"spent":true,"txid":"` + spentFixtureUnspentTxid + `","vout":0}`, 0},
		{"bananablocks unspent naming a spender", BananaBlocks, `{"spent":false,"spentTxid":"` + other + `","txid":"` + spentFixtureUnspentTxid + `","vout":0}`, 0},
		{"bitails empty object", Bitails, `{}`, 0},
		{"bitails another outpoint", Bitails, `{"txid":"` + other + `","index":7,"status":"exists","spent":false}`, 0},
		{"bitails no index", Bitails, `{"txid":"` + spentFixtureUnspentTxid + `","status":"exists","spent":false}`, 0},
		{"bitails no spent field", Bitails, `{"txid":"` + spentFixtureUnspentTxid + `","index":0,"status":"exists"}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spent, txid, _, err := spentStatusFrom(t, tc.provider, http.StatusOK, []byte(tc.body), spentFixtureUnspentTxid, tc.vout)
			if err == nil {
				t.Fatalf("got spent=%v txid=%q with no error, want the reply refused", spent, txid)
			}
			if spent || txid != "" {
				t.Fatalf("a refused reply must not report a spend: spent=%v txid=%q", spent, txid)
			}
		})
	}
}

// TestCanNameSpend: only a provider whose reply can name a spender is
// eligible to give a second opinion on "unspent".
func TestCanNameSpend(t *testing.T) {
	for name, want := range map[string]bool{WhatsOnChain: true, BananaBlocks: true, Bitails: false, "nope": false} {
		if got := CanNameSpend(name); got != want {
			t.Errorf("CanNameSpend(%q) = %v, want %v", name, got, want)
		}
	}
}
