package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/netguard"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// AdvertBasket is the basket the storage adverts' 1-sat tokens sit in. It
// repeats internal/storage.UHRPAdvertBasket, which this package cannot import;
// cmd/anvil TestAdvertBasketMatchesStorage fails if the two drift.
const AdvertBasket = "uhrp advertisements"

// summaryBaskets are the baskets the node wallet itself uses: change, received
// payments, the bond pot, and the storage adverts. An app may create others
// through the BRC-100 routes; they are not listed here.
var summaryBaskets = []string{wdk.BasketNameForChange, EarningsBasket, BondBasket, AdvertBasket}

// summaryStatuses are the wallet's own transaction statuses, each counted.
var summaryStatuses = []wdk.TxStatus{
	wdk.TxStatusCompleted, wdk.TxStatusUnproven, wdk.TxStatusSending, wdk.TxStatusUnprocessed,
	wdk.TxStatusNonFinal, wdk.TxStatusUnfail, wdk.TxStatusNoSend, wdk.TxStatusUnsigned,
	wdk.TxStatusFailed, wdk.TxStatusAborted,
}

// WalletSummary reports counts and sums. Only the operator's funding-details
// request adds legacy scanned outpoints and addresses.
//
// Balances are the spendable sats per basket, exact unless the basket is
// named in Partial, where the balance is a lower bound (summaryMaxPages). While RepairActive is true the default balance
// has not been checked against the chain.
type WalletSummary struct {
	Balances     map[string]uint64  `json:"balances"`
	Partial      []string           `json:"partial,omitempty"` // baskets whose balance is a lower bound
	Transactions map[string]int64   `json:"transactions"`
	Reconcile    ReconcileSnapshot  `json:"reconcile"`
	RepairActive bool               `json:"repair_active"`
	Unfundable   UnfundableBalance  `json:"unfundable"`
	LegacyScans  []LegacyScanDetail `json:"legacy_scans,omitempty"` // operator funding details, when requested
}

// summaryStore is the wallet storage as the summary reads it: one balance
// per basket, one count per transaction status. Neither lists rows to the
// caller. partial is true when the balance is a lower bound, because the
// basket held more outputs than one summary reads.
type summaryStore interface {
	Balance(ctx context.Context, basket string) (sats uint64, partial bool, err error)
	TxCount(ctx context.Context, status wdk.TxStatus) (int64, error)
}

type fundingSummaryStore interface {
	FundingBalance(ctx context.Context) (fundable uint64, unfundable UnfundableBalance, partial bool, err error)
}

// Output pages one balance reads, and the page size. The toolbox's
// GetBalance (storage/provider.go:819) loads every spendable output of the
// basket and preloads each one's transaction with a single IN list, which
// SQLite refuses above 32766 distinct transactions ("too many SQL
// variables"). The summary pages instead, so no read binds more than
// summaryPageSize variables. The calls a balance makes grow with the basket,
// up to summaryMaxPages; past that the balance is returned marked partial.
var (
	summaryPageSize = 10_000
	summaryMaxPages = 20
)

// providerSummaryStore is summaryStore over the toolbox storage provider,
// for one user (nil: the wallet has no user yet, so it holds nothing).
type providerSummaryStore struct {
	provider *storage.Provider
	userID   *int
	defaults defaultOutputStore
}

// newProviderSummaryStore finds the wallet's user by the wallet's identity
// key, the key the storage was migrated with (wallet.go New, Migrate): the
// same user the wallet's own calls act for (toolbox
// storage/storage_manager.go:140-153 GetAuth). It never takes "the first
// user" of an unordered read.
func (nw *NodeWallet) newProviderSummaryStore(ctx context.Context) (summaryStore, error) {
	store := providerSummaryStore{provider: nw.provider}
	if nw.inner == nil {
		return nil, errors.New("no wallet")
	}
	key, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	if err != nil || key == nil || key.PublicKey == nil {
		return nil, errors.New("wallet identity key unavailable")
	}
	userID, err := providerWalletUserID(ctx, nw.provider, hex.EncodeToString(key.PublicKey.Compressed()))
	if err != nil {
		return nil, err
	}
	store.userID = userID
	if userID != nil {
		store.defaults = providerDefaultOutputStore{provider: nw.provider, userID: userID}
	}
	return store, nil
}

// FundingBalance separates storage-spendable default outputs according to
// the same UserUTXO index the toolbox funder selects from.
func (s providerSummaryStore) FundingBalance(ctx context.Context) (uint64, UnfundableBalance, bool, error) {
	var fundable uint64
	var unfundable UnfundableBalance
	partial, err := eachDefaultFundability(ctx, s.defaults, summaryPageSize, summaryMaxPages, func(row *entity.Output, indexed bool) {
		if indexed {
			fundable += uint64(row.Satoshis)
			return
		}
		unfundable.Count++
		unfundable.Satoshis += uint64(row.Satoshis)
	})
	return fundable, unfundable, partial, err
}

// Balance sums the spendable outputs of a basket in pages of summaryPageSize,
// in toolbox order, reading at most summaryMaxPages pages. It never reports
// a sum it did not read as exact: a basket larger than that comes back
// partial.
func (s providerSummaryStore) Balance(ctx context.Context, basket string) (uint64, bool, error) {
	if s.userID == nil {
		return 0, false, nil
	}
	auth := wdk.AuthID{UserID: s.userID}
	var total uint64
	for page := 0; page < summaryMaxPages; page++ {
		listed, err := s.provider.ListOutputs(ctx, auth, wdk.ListOutputsArgs{
			Basket: primitives.StringUnder300(basket),
			Limit:  primitives.PositiveIntegerDefault10Max10000(summaryPageSize),
			Offset: primitives.PositiveInteger(page * summaryPageSize),
		})
		if err != nil {
			return 0, false, err
		}
		if listed == nil {
			return 0, false, errors.New("the wallet returned no output list")
		}
		for _, o := range listed.Outputs {
			total += uint64(o.Satoshis)
		}
		if len(listed.Outputs) < summaryPageSize || uint64(page+1)*uint64(summaryPageSize) >= uint64(listed.TotalOutputs) {
			return total, false, nil
		}
	}
	return total, true, nil
}

// TxCount is a COUNT of the wallet user's transaction rows in one status. The
// toolbox's ListTransactions cannot give it: it reads every row of the user
// first, and its TotalTransactions is the size of the returned page
// (storage/provider.go:1274-1383).
func (s providerSummaryStore) TxCount(ctx context.Context, status wdk.TxStatus) (int64, error) {
	if s.userID == nil {
		return 0, nil
	}
	return s.provider.TransactionEntity().Read().UserID().Equals(*s.userID).Status().Equals(status).Count(ctx)
}

// Summary builds the count-only summary: len(summaryBaskets) balance calls
// and len(summaryStatuses) count calls, whatever the wallet's size.
func (nw *NodeWallet) Summary(ctx context.Context) (*WalletSummary, error) {
	store := nw.summarySource
	if store == nil {
		if nw.provider == nil {
			return nil, errors.New("no wallet storage")
		}
		var err error
		if store, err = nw.newProviderSummaryStore(ctx); err != nil {
			return nil, err
		}
	}
	out := &WalletSummary{
		Balances:     make(map[string]uint64, len(summaryBaskets)),
		Transactions: make(map[string]int64, len(summaryStatuses)),
	}
	for _, basket := range summaryBaskets {
		var sats uint64
		var partial bool
		var err error
		if basket == wdk.BasketNameForChange {
			if funding, ok := store.(fundingSummaryStore); ok {
				sats, out.Unfundable, partial, err = funding.FundingBalance(ctx)
			} else {
				sats, partial, err = store.Balance(ctx, basket)
			}
		} else {
			sats, partial, err = store.Balance(ctx, basket)
		}
		if err != nil {
			return nil, err
		}
		out.Balances[basket] = sats
		if partial {
			out.Partial = append(out.Partial, basket)
		}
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
		slog.Warn("wallet summary failed", "error_class", netguard.ErrorClass(err))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "wallet summary unavailable"})
		return
	}
	if r.URL.Query().Get("funding") == "details" && summary.Unfundable.Count > 0 {
		summary.LegacyScans = nw.legacyScanDetails(r.Context())
	}
	writeJSON(w, http.StatusOK, summary)
}
