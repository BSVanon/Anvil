package wallet

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// advertBasketName is the basket the storage adverts' 1-sat tokens sit in
// (internal/storage/advertiser.go uhrpAdvertBasket, which this package cannot
// import).
const advertBasketName = "uhrp advertisements"

// summaryBaskets are the baskets the node wallet itself uses: change, received
// payments, the bond pot, and the storage adverts. An app may create others
// through the BRC-100 routes; they are not listed here.
var summaryBaskets = []string{wdk.BasketNameForChange, EarningsBasket, BondBasket, advertBasketName}

// summaryStatuses are the wallet's own transaction statuses, each counted.
var summaryStatuses = []wdk.TxStatus{
	wdk.TxStatusCompleted, wdk.TxStatusUnproven, wdk.TxStatusSending, wdk.TxStatusUnprocessed,
	wdk.TxStatusNonFinal, wdk.TxStatusUnfail, wdk.TxStatusNoSend, wdk.TxStatusUnsigned,
	wdk.TxStatusFailed, wdk.TxStatusAborted,
}

// WalletSummary is GET /wallet/summary: counts and sums only. It names no
// transaction, outpoint, address or script.
//
// Balances are the spendable sats per basket, exact, as the toolbox's
// GetBalance reports them. While RepairActive is true the default balance
// has not been checked against the chain.
type WalletSummary struct {
	Balances     map[string]uint64 `json:"balances"`
	Transactions map[string]int64  `json:"transactions"`
	Reconcile    ReconcileSnapshot `json:"reconcile"`
	RepairActive bool              `json:"repair_active"`
}

// summaryStore is the wallet storage as the summary reads it: one balance
// per basket, one count per transaction status. Neither lists rows to the
// caller.
type summaryStore interface {
	Balance(ctx context.Context, basket string) (uint64, error)
	TxCount(ctx context.Context, status wdk.TxStatus) (int64, error)
}

// providerSummaryStore is summaryStore over the toolbox storage provider.
type providerSummaryStore struct{ provider *storage.Provider }

// Balance is the toolbox's GetBalance (storage/provider.go:819) for the
// wallet's user. The node wallet has exactly one user, created on first use:
// a wallet with no user yet holds nothing.
func (s providerSummaryStore) Balance(ctx context.Context, basket string) (uint64, error) {
	users, err := s.provider.UserEntity().Read().Find(ctx)
	if err != nil {
		return 0, err
	}
	if len(users) == 0 || users[0] == nil {
		return 0, nil
	}
	id := users[0].ID
	return s.provider.GetBalance(ctx, wdk.AuthID{UserID: &id}, basket)
}

// TxCount is a COUNT of the wallet's transaction rows in one status. The
// toolbox's ListTransactions cannot give it: it reads every row of the user
// first, and its TotalTransactions is the size of the returned page
// (storage/provider.go:1274-1383).
func (s providerSummaryStore) TxCount(ctx context.Context, status wdk.TxStatus) (int64, error) {
	return s.provider.TransactionEntity().Read().Status().Equals(status).Count(ctx)
}

// Summary builds the count-only summary: len(summaryBaskets) balance calls
// and len(summaryStatuses) count calls, whatever the wallet's size.
func (nw *NodeWallet) Summary(ctx context.Context) (*WalletSummary, error) {
	store := nw.summarySource
	if store == nil {
		if nw.provider == nil {
			return nil, errors.New("no wallet storage")
		}
		store = providerSummaryStore{provider: nw.provider}
	}
	out := &WalletSummary{
		Balances:     make(map[string]uint64, len(summaryBaskets)),
		Transactions: make(map[string]int64, len(summaryStatuses)),
	}
	for _, basket := range summaryBaskets {
		sats, err := store.Balance(ctx, basket)
		if err != nil {
			return nil, err
		}
		out.Balances[basket] = sats
	}
	for _, status := range summaryStatuses {
		n, err := store.TxCount(ctx, status)
		if err != nil {
			return nil, err
		}
		out.Transactions[string(status)] = n
	}
	out.Reconcile = nw.ReconcileSnapshot()
	out.RepairActive = out.Reconcile.RepairActive()
	return out, nil
}

// handleSummary answers GET /wallet/summary. A storage fault is a bare 503:
// the raw error stays in the log.
func (nw *NodeWallet) handleSummary(w http.ResponseWriter, r *http.Request) {
	summary, err := nw.Summary(r.Context())
	if err != nil {
		slog.Warn("wallet summary failed", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "wallet summary unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
