package wallet

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// NewerSweep holds the fake store to the provider's contract: a sweep with
// the description and a higher row id that is pending, or that was created
// at or after youngSince.
func (s *fakeReconcileStore) NewerSweep(_ context.Context, description string, thanID uint, youngSince time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID <= thanID || !hasLabel(row.Labels, sweepLabel) || row.Description != description {
			continue
		}
		if inReconcileScope(row.Status) || !row.CreatedAt.Before(youngSince) {
			return true, nil
		}
	}
	return false, nil
}

// CheckDetailedFresh answers from fresh when it has an answer for outpoint,
// else as CheckDetailed does.
func (f *fakeSpends) CheckDetailedFresh(_ context.Context, outpoint string) (spendwatch.DetailedResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.freshCalls++
	if result, ok := f.fresh[outpoint]; ok {
		return result, nil
	}
	if result, ok := f.results[outpoint]; ok {
		return result, nil
	}
	return spendwatch.DetailedResult{Status: spendwatch.StatusUnknown}, nil
}

func (f *fakeSpends) setFresh(outpoint string, result spendwatch.DetailedResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fresh == nil {
		f.fresh = map[string]spendwatch.DetailedResult{}
	}
	f.fresh[outpoint] = result
}

func (f *fakeSpends) freshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.freshCalls
}

// arcNetwork is an ARC endpoint behind the test transport: it records each
// posted transaction's txid and answers it with status.
type arcNetwork struct {
	mu     sync.Mutex
	posted []string
	status string
}

func (n *arcNetwork) posts(txid string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, posted := range n.posted {
		if posted == txid {
			count++
		}
	}
	return count
}

func (n *arcNetwork) total() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.posted)
}

func (n *arcNetwork) serve(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodPost || !strings.HasSuffix(request.URL.Path, "/v1/tx") {
		return httpResponse(http.StatusNotFound, `{"detail":"not found"}`), nil
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	tx, err := transaction.NewTransactionFromBytes(body)
	if err != nil {
		return httpResponse(http.StatusBadRequest, `{"detail":"malformed"}`), nil
	}
	txid := tx.TxID().String()
	n.mu.Lock()
	n.posted = append(n.posted, txid)
	status := n.status
	n.mu.Unlock()
	answer, _ := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: status})
	return httpResponse(http.StatusOK, string(answer)), nil
}

// tmpServicesWithARC is tmpServices with a broadcaster that reaches an ARC
// endpoint through the test transport.
func tmpServicesWithARC(t *testing.T) (*AnvilServices, *arcNetwork) {
	t.Helper()
	network := &arcNetwork{status: "SEEN_ON_NETWORK"}
	useWalletTestTransport(t, network.serve)
	hdir, err := os.MkdirTemp("", "anvil-wallet-headers-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(hdir) })
	hs, err := headers.NewTestStore(hdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	pdir, err := os.MkdirTemp("", "anvil-wallet-proofs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(pdir) })
	ps, err := spv.NewProofStore(pdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(),
		txrelay.NewARCClient("http://reconcile-arc.test", ""), slog.Default())
	return NewAnvilServices(hs, ps, broadcaster), network
}
