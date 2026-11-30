package certgate

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type claimantGateTransport func(*http.Request) (*http.Response, error)

func (f claimantGateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func claimantGateResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

type gateProviderSource struct {
	local map[string]*transaction.Transaction
	p     *txsource.Providers
}

func (s gateProviderSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	if tx := s.local[txid]; tx != nil {
		return tx, nil
	}
	raw, _, err := s.p.FetchRawTx(ctx, txid)
	if err != nil {
		return nil, err
	}
	return transaction.NewTransactionFromBytes(raw)
}

func (gateProviderSource) TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error) {
	return spendwatch.UnminedTransactionHeight, nil
}

func newClaimantRawGate(t *testing.T, mode string) (*Gate, certFixture, string, string, *atomic.Int64) {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	source := transaction.NewTransaction()
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: source.TxID(), SourceTxOutIndex: 0, UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	var claimantRaw atomic.Int64
	old := http.DefaultTransport
	http.DefaultTransport = claimantGateTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "woc.invalid" && strings.HasSuffix(r.URL.Path, "/spent"):
			return claimantGateResponse(http.StatusOK, fmt.Sprintf(`{"txid":%q,"vin":0,"status":"confirmed"}`, spend.TxID().String())), nil
		case r.URL.Host == "woc.invalid" && strings.HasSuffix(r.URL.Path, "/hex"):
			claimantRaw.Add(1)
			return claimantGateResponse(http.StatusOK, spend.Hex()), nil
		case r.URL.Host == "bb.invalid" && strings.HasSuffix(r.URL.Path, "/spend"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			return claimantGateResponse(http.StatusOK, fmt.Sprintf(`{"spent":false,"txid":%q,"vout":0}`, parts[len(parts)-3])), nil
		case r.URL.Host == "bb.invalid" && strings.HasSuffix(r.URL.Path, "/hex"):
			return claimantGateResponse(http.StatusNotFound, ""), nil
		default:
			return claimantGateResponse(http.StatusServiceUnavailable, ""), nil
		}
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	p, err := txsource.NewProviders([]string{txsource.WhatsOnChain, txsource.BananaBlocks}, txsource.URLOverrides{
		WhatsOnChain: "http://woc.invalid", BananaBlocks: "http://bb.invalid",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	src := gateProviderSource{local: map[string]*transaction.Transaction{source.TxID().String(): source}, p: p}
	watch := spendwatch.New(spendwatch.Config{RequestGap: time.Millisecond, Verifier: SpendVerifier(src), Providers: p})
	f := newCertFixture(t)
	gate, err := New(Config{
		Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: mode, Recheck: time.Hour, Watcher: watch,
	})
	if err != nil {
		t.Fatal(err)
	}
	outpoint := (&transaction.Outpoint{Txid: *source.TxID(), Index: 0}).String()
	return gate, f, outpoint, spend.TxID().String(), &claimantRaw
}

func TestCertificateSitesFetchGenuineSpendFromClaimingProvider(t *testing.T) {
	for _, mode := range revocationModes {
		for _, site := range []string{"new admission", "admitted recheck", "restore"} {
			t.Run(mode+"/"+site, func(t *testing.T) {
				gate, f, outpoint, _, rawCalls := newClaimantRawGate(t, mode)
				identity := hex.EncodeToString(f.subject.PubKey().Compressed())
				switch site {
				case "new admission":
					op, err := transaction.OutpointFromString(outpoint)
					if err != nil {
						t.Fatal(err)
					}
					err = gate.Verify(t.Context(), f.subject.PubKey(), f.certificate(t, f.subject.PubKey(), op))
					if err == nil || !strings.Contains(err.Error(), ErrRevoked.Error()) {
						t.Fatalf("got %v, want ErrRevoked", err)
					}
				case "admitted recheck":
					key := cacheKey{identity: identity, typ: f.typ, outpoint: outpoint}
					if err := gate.remember(key, outpoint, time.Now().Add(-time.Hour)); err != nil {
						t.Fatal(err)
					}
					if gate.Admitted(t.Context(), identity) {
						t.Fatal("revoked admission remained admitted")
					}
				case "restore":
					if err := gate.RestoreAdmission(t.Context(), identity, outpoint); !errors.Is(err, ErrRevoked) {
						t.Fatalf("got %v, want ErrRevoked", err)
					}
				}
				if got := rawCalls.Load(); got != 1 {
					t.Fatalf("claimant raw calls=%d, want 1", got)
				}
			})
		}
	}
}

func TestRestoreWithExpiredContextTreatsCachedUnspentAsCheckError(t *testing.T) {
	old := http.DefaultTransport
	http.DefaultTransport = claimantGateTransport(func(*http.Request) (*http.Response, error) {
		return claimantGateResponse(http.StatusNotFound, ""), nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	p, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: "http://woc.invalid"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	watch := spendwatch.New(spendwatch.Config{RequestGap: time.Millisecond, Verifier: func(context.Context, string, string) (int, error) { return 0, nil }, Providers: p})
	f := newCertFixture(t)
	outpoint := f.outpoint.String()
	if spent, _, err := watch.Check(context.Background(), outpoint); err != nil || spent {
		t.Fatalf("prime cache: spent=%v err=%v", spent, err)
	}
	gate, err := New(Config{
		Certifiers: []string{hex.EncodeToString(f.certifier.PubKey().Compressed())}, Types: []string{f.typ},
		RevocationCheck: "strict", Recheck: time.Hour, Watcher: watch,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(f.subject.PubKey().Compressed())
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	before := time.Now()
	err = gate.RestoreAdmission(ctx, identity, outpoint)
	if !errors.Is(err, ErrRestoredUnchecked) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want ErrRestoredUnchecked wrapping deadline exceeded", err)
	}
	if gate.Stats()["certgate_check_errors"] != 1 {
		t.Fatalf("check errors=%d, want 1", gate.Stats()["certgate_check_errors"])
	}
	if !gate.AdmissionMatches(identity, outpoint) {
		t.Fatal("unchecked restore was not kept and pinned")
	}
	key := cacheKey{identity: identity, typ: restoredAdmissionType, outpoint: outpoint}
	gate.mu.Lock()
	expires := gate.cache[key].expires
	gate.mu.Unlock()
	if expires.After(before.Add(lazyRetry + time.Second)) {
		t.Fatalf("next check scheduled after %v, want the short retry", expires.Sub(before))
	}
}
