package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// The manual entries' share of the journal limit, less the per-entry headroom.
const manualSigningCap = 8<<20 - 128*64

type oversizeRegtest struct {
	f     *advertAdminFixture
	rpc   advertRegtestRPC
	nw    *anvilwallet.NodeWallet
	chain interface {
		CurrentHeight(context.Context) (uint32, error)
	}
	deps        nodepost.Dependencies
	cfg         *config.Config
	poster      *advertCaptureSubmit
	signer      *advertCaptureAction
	ship, slap  transaction.Outpoint
	path        string
	deliveries  []string
	seedHeaders func()
}

func newOversizeRegtest(t *testing.T, rpc advertRegtestRPC) *oversizeRegtest {
	t.Helper()
	f := newAdvertAdminFixture(t)
	nw, chain, walk, _, _ := openAdvertRegtestWallet(t, f, rpc)
	w := nw.Wallet()
	f.adv.Wallet, f.eng.ChainTracker = w, chain
	f.eng.Broadcaster = &advertAcceptingBroadcaster{}
	o := &oversizeRegtest{f: f, rpc: rpc, nw: nw, chain: chain, seedHeaders: func() { rpc.seedHeaders(t, chain) }}
	o.ship, o.slap = rpc.mintAdverts(t, f)
	o.deps = nodepost.Dependencies{Wallet: nw, Headers: chain, Broadcaster: walk, Proofs: rpc}
	o.cfg = newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL)
	o.cfg.Overlay.SHIPTrackers = []string{"https://tracker.invalid"}
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "127.0.0.1" && r.URL.Path == "/v1/tx" {
			return http.DefaultTransport.RoundTrip(r)
		}
		if r.URL.Host != "tracker.invalid" {
			t.Fatalf("unexpected tracker request: %s", r.URL.Host)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		o.deliveries = append(o.deliveries, advertTestTaggedID(t, overlay.TaggedBEEF{Beef: raw}))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(trackerSteak(r))), Header: make(http.Header), Request: r}, nil
	}))
	o.path = filepath.Join(o.cfg.Node.DataDir, "nodepost.json")
	o.poster = &advertCaptureSubmit{Poster: nodepost.Open(o.cfg.Node.DataDir, 2, o.deps)}
	o.signer = &advertCaptureAction{Interface: w}
	o.wire(t, o.poster.Poster)
	o.f.ops.Posting = o.poster
	return o
}

// wire runs the real startup wiring, including startup recovery.
func (o *oversizeRegtest) wire(t *testing.T, p *nodepost.Poster) {
	t.Helper()
	rt := &nodeRuntime{cfg: o.cfg, logger: newFederationTestLogger(), v3Eng: o.f.eng, shipStore: o.f.seed.ship,
		slapStore: o.f.seed.slap, anvilStore: o.f.seed.store, nodePoster: p}
	nw := o.nw
	rt.wireAdminAdvertisements(o.signer, func(ctx context.Context, ref []byte, id *chainhash.Hash) api.AdvertActionState {
		return api.AdvertActionState(nw.AdvertWithdrawalState(ctx, ref, id, federation.ManualRevocationLabel))
	}, func(ctx context.Context, ref []byte) ([]byte, *chainhash.Hash) {
		return nw.AdvertWithdrawalSigned(ctx, ref, federation.ManualRevocationLabel)
	})
	t.Cleanup(rt.close)
	o.f.ops, o.f.server = rt.advertOps, o.f.newServer(t, rt.advertOps, false)
}

func (o *oversizeRegtest) post(t *testing.T, outpoint transaction.Outpoint) (int, string) {
	t.Helper()
	res := o.f.postOutpoint(t, outpoint)
	return res.Code, res.Body.String()
}

// mine posts every signed entry and mines it; merge also settles it.
func (o *oversizeRegtest) mine(t *testing.T, p *nodepost.Poster, id string, merge bool) {
	t.Helper()
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	o.rpc.must(t, "getmempoolentry", id)
	o.rpc.mine(t, 1, regtestAdvertMiner(t))
	assertAdvertMined(t, o.rpc, id)
	if merge {
		o.seedHeaders()
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// manualBytes measures the manual entries as the journal's manual limit does.
func (o *oversizeRegtest) manualBytes(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(o.path)
	if err != nil {
		t.Fatal(err)
	}
	var j struct{ Entries []json.RawMessage }
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	size, n := len(`{"version":2,"entries":[]}`), 0
	for _, e := range j.Entries {
		var head struct{ Kind string }
		if json.Unmarshal(e, &head) == nil && head.Kind == string(nodepost.ManualWithdrawal) {
			size, n = size+len(e), n+1
		}
	}
	if n > 1 {
		size += n - 1
	}
	return size
}

// assertKept checks the mined action was neither aborted nor released.
func (o *oversizeRegtest) assertKept(t *testing.T, stage, id, reference string, coins []string) {
	t.Helper()
	txid, err := chainhash.NewHashFromHex(id)
	if err != nil {
		t.Fatal(err)
	}
	if state := o.nw.AdvertWithdrawalState(t.Context(), []byte(reference), txid, federation.ManualRevocationLabel); state == "aborted" || state == "unsigned" {
		t.Fatalf("%s: the mined withdrawal was %s", stage, state)
	}
	for _, coin := range coins {
		if slices.ContainsFunc(regtestAdvertSpendables(t, o.f.adv.Wallet), func(out wallet.Output) bool { return out.Outpoint.String() == coin }) {
			t.Fatalf("%s: spent coin %s is spendable in the wallet", stage, coin)
		}
		op, err := transaction.OutpointFromString(coin)
		if err != nil {
			t.Fatal(err)
		}
		if utxo := o.rpc.must(t, "gettxout", op.Txid.String(), strconv.FormatUint(uint64(op.Index), 10), "false"); utxo != "" && utxo != "null" {
			t.Fatalf("%s: node sees %s unspent: %s", stage, coin, utxo)
		}
	}
}

// signedTxID reads the txid of a freshly signed withdrawal from its answer.
func signedTxID(t *testing.T, code int, body string) string {
	t.Helper()
	var reply api.AdvertRevokeResult
	if code != http.StatusOK && code != http.StatusAccepted || json.Unmarshal([]byte(body), &reply) != nil || reply.TxID == "" {
		t.Fatalf("expected a signed withdrawal, got %d %s", code, body)
	}
	return reply.TxID
}

func (o *oversizeRegtest) entry(t *testing.T, p *nodepost.Poster, outpoint transaction.Outpoint) nodepost.Entry {
	t.Helper()
	entries, err := p.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Kind == nodepost.ManualWithdrawal && slices.Contains(e.Intent.Outpoints, outpoint.String()) {
			return e
		}
	}
	t.Fatalf("no withdrawal of %s in %d entries", outpoint, len(entries))
	return nodepost.Entry{}
}

func TestAdvertRegtestOversizedRecovery(t *testing.T) {
	rpc := requireAdvertRegtest(t)
	// A restored journal holds a padding reservation beside the real intent.
	// The real withdrawal was posted and mined; its recovered signed bytes no
	// longer fit. Recovery keeps it until the padding is released.
	t.Run("restored-journal-with-padding-reservation", func(t *testing.T) {
		o := newOversizeRegtest(t, rpc)
		fixed := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
		// Another operator withdrawal's reservation, keyed as the API keys it.
		fake := strings.Repeat("aa", 32) + ".0"
		padKey := fmt.Sprintf("withdraw:%x", sha256.Sum256([]byte(fake)))
		pad := func(p *nodepost.Poster, url string) {
			intent := nodepost.Intent{Names: []string{"tm_pad"}, Topics: []string{"tm_ship"}, Outpoints: []string{fake},
				Selection: ":" + fake, Reference: "pad-reference", Reserved: []string{fake}}
			if err := p.Reserve(padKey, nodepost.ManualWithdrawal, intent, []nodepost.Tracker{{URL: url, Topics: intent.Topics}}, fixed); err != nil {
				t.Fatalf("padding reservation: %v", err)
			}
		}
		var saved []byte
		o.poster.beforeSubmit = func() {
			o.poster.beforeSubmit = nil
			const base = "https://pad.invalid/"
			pad(o.poster.Poster, base)
			measured := o.manualBytes(t)
			if err := o.poster.ConfirmAbort(padKey, "pad-reference"); err != nil {
				t.Fatal(err)
			}
			// Leave about 800 bytes under the signing cap with both intents.
			pad(o.poster.Poster, base+strings.Repeat("a", manualSigningCap-800-measured))
			var err error
			if saved, err = os.ReadFile(o.path); err != nil {
				t.Fatal(err)
			}
			if err := o.poster.ConfirmAbort(padKey, "pad-reference"); err != nil {
				t.Fatal(err)
			}
		}
		code, body := o.post(t, o.ship)
		id := signedTxID(t, code, body)
		real := o.entry(t, o.poster.Poster, o.ship)
		// Posted and mined; the wallet has not merged its proof yet.
		o.mine(t, o.poster.Poster, id, false)
		o.assertKept(t, "mined", id, real.Intent.Reference, real.Original.Funding)

		if err := os.WriteFile(o.path, saved, 0o600); err != nil {
			t.Fatal(err)
		}
		reopened := nodepost.Open(o.cfg.Node.DataDir, 2, o.deps)
		o.wire(t, reopened)
		o.assertKept(t, "startup recovery", id, real.Intent.Reference, real.Original.Funding)
		code, body = o.post(t, o.ship)
		if code != http.StatusServiceUnavailable || strings.Contains(body, "ERR_ADVERT_REVOKE_TOO_LARGE") {
			t.Fatalf("repeated request after the restore = %d %s", code, body)
		}
		o.assertKept(t, "repeated request", id, real.Intent.Reference, real.Original.Funding)
		if kept := o.entry(t, reopened, o.ship); kept.Stage != nodepost.StageIntent || !slices.Equal(kept.Intent.Reserved, real.Intent.Reserved) {
			t.Fatalf("the reservation was released: %+v", kept)
		}
		tip, err := o.chain.CurrentHeight(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if rows := reopened.Doctor(tip); !slices.ContainsFunc(rows, func(r doctor.Result) bool { return r.Code == "advert_recovery_too_large" }) {
			t.Fatalf("doctor rows %+v", rows)
		}

		// The padding finishes: the existing chain-checking recovery takes over.
		if err := reopened.ConfirmAbort(padKey, "pad-reference"); err != nil {
			t.Fatal(err)
		}
		if code, body := o.post(t, o.ship); pendingAdvertID(t, code, []byte(body)) != id {
			t.Fatalf("released space did not resume the original withdrawal: %d %s", code, body)
		}
		o.seedHeaders()
		if err := reopened.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		code, body = o.post(t, o.ship)
		if code != http.StatusOK || !strings.Contains(body, id) || o.signer.creates != 1 || o.signer.signs != 1 {
			t.Fatalf("recovered withdrawal = %d %s, wallet create/sign %d/%d", code, body, o.signer.creates, o.signer.signs)
		}
		o.assertKept(t, "settled", id, real.Intent.Reference, real.Original.Funding)
		if !slices.Equal(o.deliveries, []string{id}) {
			t.Fatalf("deliveries %v", o.deliveries)
		}
	})

	// Two real withdrawals. The restored journal holds the settled, undelivered
	// first one and the second one's intent. The second really posted and
	// mined; its recovered bytes don't fit beside the first.
	t.Run("two-real-withdrawals", func(t *testing.T) {
		o := newOversizeRegtest(t, rpc)
		var firstIntent int
		o.poster.beforeSubmit = func() { o.poster.beforeSubmit, firstIntent = nil, o.manualBytes(t) }
		code, body := o.post(t, o.ship)
		first := signedTxID(t, code, body)
		firstEntry := o.entry(t, o.poster.Poster, o.ship)
		o.mine(t, o.poster.Poster, first, true)
		settled := o.manualBytes(t)
		// The second intent matches the first but for its padded SLAP tracker.
		const url = "https://tracker.invalid/"
		k := manualSigningCap - 764 - settled - 1 - (firstIntent - len(`{"version":2,"entries":[]}`) - len("https://tracker.invalid")) - len(url)
		o.cfg.Overlay.SLAPTrackers = []string{url + strings.Repeat("a", k)}
		o.f.ops.Trackers["tm_slap"] = o.cfg.Overlay.SLAPTrackers
		var saved []byte
		o.poster.beforeSubmit = func() {
			o.poster.beforeSubmit = nil
			var err error
			if saved, err = os.ReadFile(o.path); err != nil {
				t.Fatal(err)
			}
			// The first withdrawal finishes delivery, so the second fits.
			if err := o.f.ops.RetryDelivery(t.Context(), firstEntry.Key); err != nil {
				t.Fatal(err)
			}
		}
		code, body = o.post(t, o.slap)
		second := signedTxID(t, code, body)
		secondEntry := o.entry(t, o.poster.Poster, o.slap)
		if saved == nil || len(o.deliveries) == 0 || o.deliveries[0] != first {
			t.Fatalf("fixture: saved %d bytes, deliveries %v", len(saved), o.deliveries)
		}
		o.mine(t, o.poster.Poster, second, false)
		o.assertKept(t, "mined", second, secondEntry.Intent.Reference, secondEntry.Original.Funding)

		if err := os.WriteFile(o.path, saved, 0o600); err != nil {
			t.Fatal(err)
		}
		reopened := nodepost.Open(o.cfg.Node.DataDir, 2, o.deps)
		o.wire(t, reopened)
		o.assertKept(t, "startup recovery", second, secondEntry.Intent.Reference, secondEntry.Original.Funding)
		o.assertKept(t, "startup recovery", first, firstEntry.Intent.Reference, firstEntry.Original.Funding)
		tip, err := o.chain.CurrentHeight(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if rows := reopened.Doctor(tip); !slices.ContainsFunc(rows, func(r doctor.Result) bool { return r.Code == "advert_recovery_too_large" }) {
			t.Fatalf("startup recovery did not meet the size refusal: %+v", rows)
		}
		// Startup finished the first; the repeated second request now fits.
		if code, body := o.post(t, o.slap); pendingAdvertID(t, code, []byte(body)) != second {
			t.Fatalf("repeated second request = %d %s", code, body)
		}
		o.assertKept(t, "repeated request", second, secondEntry.Intent.Reference, secondEntry.Original.Funding)
		if o.signer.creates != 2 || o.signer.signs != 2 {
			t.Fatalf("wallet create/sign %d/%d", o.signer.creates, o.signer.signs)
		}
	})
}
