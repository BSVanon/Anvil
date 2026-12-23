package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// This file proves ReconcilePrivateHomeAdmissions end to end against a real
// certgate.Gate and spendwatch.Watcher on the Providers path, each provider
// with its real client and gate, in the default provider order. Only a
// verified spend revokes a member; the api pass broadcasts exactly the
// revocations returned (reconcilePrivateHomeAdmissions), so a test that
// sees none returned sees none broadcast. A revocation check that cannot be
// made keeps the member, restored with a short recheck.

// homeSpendStub is one test server standing in for every provider's
// spent-status endpoint, in each provider's reply shape, echoing the
// outpoint asked about. Every provider answers "unspent", except that for
// an outpoint of a txid in spends each provider able to name a spend claims
// that spender (Bitails answers its "unknown"). With fail set every
// provider answers HTTP 500; a request about a txid in hang is held until
// it ends.
type homeSpendStub struct {
	srv     *httptest.Server
	release chan struct{}

	mu     sync.Mutex
	spends map[string]string
	hang   map[string]bool
	fail   bool
	calls  int
}

func newHomeSpendStub(t *testing.T) *homeSpendStub {
	t.Helper()
	s := &homeSpendStub{release: make(chan struct{}), spends: map[string]string{}, hang: map[string]bool{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	t.Cleanup(func() { close(s.release) }) // runs first: frees held requests
	return s
}

func (s *homeSpendStub) update(fn func(*homeSpendStub)) {
	s.mu.Lock()
	fn(s)
	s.mu.Unlock()
}

func (s *homeSpendStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *homeSpendStub) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	provider, txid, voutText := parts[0], parts[2], parts[3]
	if provider == txsource.Bitails {
		voutText = parts[4]
	}
	vout, _ := strconv.ParseUint(voutText, 10, 32)
	s.mu.Lock()
	s.calls++
	spender, hang, fail := s.spends[txid], s.hang[txid], s.fail
	s.mu.Unlock()
	if hang {
		select {
		case <-r.Context().Done():
		case <-s.release:
		}
		return
	}
	code, body := http.StatusOK, ""
	switch {
	case fail:
		code, body = http.StatusInternalServerError, `{"error":"stub"}`
	case provider == txsource.WhatsOnChain && spender != "":
		body = `{"txid":"` + spender + `","vin":0,"status":"confirmed"}`
	case provider == txsource.WhatsOnChain:
		code, body = http.StatusNotFound, `{"error":"not found"}`
	case provider == txsource.BananaBlocks && spender != "":
		body = fmt.Sprintf(`{"spent":true,"spentTxid":"%s","txid":"%s","vout":%d,"spendScope":"confirmed"}`, spender, txid, vout)
	case provider == txsource.BananaBlocks:
		body = fmt.Sprintf(`{"spent":false,"txid":"%s","vout":%d}`, txid, vout)
	case spender != "":
		body = fmt.Sprintf(`{"txid":"%s","index":%d,"status":"unknown"}`, txid, vout)
	default:
		body = fmt.Sprintf(`{"txid":"%s","index":%d,"status":"exists","spent":false}`, txid, vout)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// homeTxSource serves transactions by txid, for the script verifier.
type homeTxSource map[string]*transaction.Transaction

func (s homeTxSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	if tx, ok := s[txid]; ok {
		return tx, nil
	}
	return nil, errors.New("transaction not found")
}

func (homeTxSource) TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error) {
	return spendwatch.UnminedTransactionHeight, nil
}

// homeFixture is a private home registry of members, each admitted with its
// own revocation outpoint, output 0 of a transaction in txs locked by
// "OP_1 OP_EQUAL". Members are in the order ReconcilePrivateHomeAdmissions
// takes them.
type homeFixture struct {
	registry *messaging.PrivateHomeStore
	members  []string
	issued   []int64
	sources  []*transaction.Transaction
	txs      homeTxSource
}

func newHomeFixture(t *testing.T, n int) *homeFixture {
	t.Helper()
	home, _ := ec.NewPrivateKey()
	homeHex := hex.EncodeToString(home.PubKey().Compressed())
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &homeFixture{
		registry: messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{MaxMembers: 10, MaxTTL: 3600, AllowedHomes: []string{homeHex}}),
		txs:      homeTxSource{},
	}
	keys := make([]*ec.PrivateKey, n)
	for i := range keys {
		keys[i], _ = ec.NewPrivateKey()
	}
	sort.Slice(keys, func(a, b int) bool {
		return hex.EncodeToString(keys[a].PubKey().Compressed()) < hex.EncodeToString(keys[b].PubKey().Compressed())
	})
	lock := script.Script{script.Op1, script.OpEQUAL}
	for i, key := range keys {
		source := transaction.NewTransaction()
		source.LockTime = uint32(i + 1)
		source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
		f.txs[source.TxID().String()] = source
		claim := signedHTTPPrivateHome(t, key, []string{homeHex}, time.Now().UnixMilli())
		if err := f.registry.ApplyAdmitted(t.Context(), claim, f.outpointOf(source)); err != nil {
			t.Fatal(err)
		}
		f.members, f.issued, f.sources = append(f.members, claim.Member), append(f.issued, claim.IssuedAt), append(f.sources, source)
	}
	return f
}

func (f *homeFixture) outpointOf(source *transaction.Transaction) string {
	return (&transaction.Outpoint{Txid: *source.TxID(), Index: 0}).String()
}

func (f *homeFixture) outpoint(i int) string { return f.outpointOf(f.sources[i]) }
func (f *homeFixture) txid(i int) string     { return f.sources[i].TxID().String() }

// spend adds a script-valid spend of member i's revocation outpoint to txs
// and returns its txid.
func (f *homeFixture) spend(i int) string {
	unlock := script.Script{script.Op1}
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: f.sources[i].TxID(), SourceTxOutIndex: 0, UnlockingScript: &unlock, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	f.txs[spend.TxID().String()] = spend
	return spend.TxID().String()
}

// requireCurrent fails unless exactly the members marked true are current.
func (f *homeFixture) requireCurrent(t *testing.T, want ...bool) {
	t.Helper()
	for i, member := range f.members {
		if _, current, err := f.registry.Current(member); err != nil || current != want[i] {
			t.Fatalf("member %d current=%v (error %v), want %v", i, current, err, want[i])
		}
	}
}

// cutoffs returns the revocation cutoffs the registry has recorded.
func (f *homeFixture) cutoffs(t *testing.T) []messaging.PrivateHomeRevocation {
	t.Helper()
	var out []messaging.PrivateHomeRevocation
	if err := f.registry.ForEachRevocationPage(10, func(page []messaging.PrivateHomeRevocation) error {
		out = append(out, page...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// homeClock is a settable clock for certgate.Config.Now.
type homeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *homeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *homeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// newHomeGate is a gate in mode over a real Watcher asking the stub's
// providers in the default order, each with its real gate, and checking
// every claimed spend with a script verifier over src. gap is the
// Watcher's RequestGap; zero means its default.
func newHomeGate(t *testing.T, mode string, gap time.Duration, src homeTxSource, stub *homeSpendStub, clock *homeClock) *certgate.Gate {
	t.Helper()
	gate, _ := newHomeGateWatch(t, mode, gap, src, stub, clock)
	return gate
}

// newHomeGateWatch is newHomeGate, returning its Watcher too.
func newHomeGateWatch(t *testing.T, mode string, gap time.Duration, src homeTxSource, stub *homeSpendStub, clock *homeClock) (*certgate.Gate, *spendwatch.Watcher) {
	t.Helper()
	providers, err := txsource.NewProviders(txsource.DefaultOrder, txsource.URLOverrides{
		WhatsOnChain: stub.srv.URL + "/" + txsource.WhatsOnChain,
		BananaBlocks: stub.srv.URL + "/" + txsource.BananaBlocks,
		Bitails:      stub.srv.URL + "/" + txsource.Bitails,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	watch := spendwatch.New(spendwatch.Config{
		MaxWatched: spendwatch.DefaultMaxWatched, RequestGap: gap,
		Verifier: certgate.SpendVerifier(src), Providers: providers,
	})
	certifier, _ := ec.NewPrivateKey()
	typeBytes := make([]byte, 32)
	typeBytes[0] = 1
	cfg := certgate.Config{
		Certifiers: []string{hex.EncodeToString(certifier.PubKey().Compressed())},
		Types:      []string{base64.StdEncoding.EncodeToString(typeBytes)}, RevocationCheck: mode,
		Recheck: time.Hour, Watcher: watch,
	}
	if clock != nil {
		cfg.Now = clock.Now
	}
	gate, err := certgate.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return gate, watch
}
