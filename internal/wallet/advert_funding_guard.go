package wallet

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	advertOutputHeldCode = "wallet_advert_output_held"
	advertPostHeldCode   = "wallet_send_with_held"
)

var (
	errAdvertOutputHeld = errors.New(advertOutputHeldCode)
	errAdvertPostHeld   = errors.New(advertPostHeldCode)
)

type advertFundingGuard struct {
	poster     atomic.Pointer[nodepost.Poster]
	mu         sync.Mutex
	generation atomic.Uint64
}

// SetNodePoster wires the wallet guards before serving requests.
func (nw *NodeWallet) SetNodePoster(p *nodepost.Poster) {
	nw.advertFunding.poster.Store(p)
}

func (nw *NodeWallet) heldAdvertTransactions(ctx context.Context) (map[string]bool, error) {
	p := nw.advertFunding.poster.Load()
	if p == nil {
		return nil, nil
	}
	held := make(map[string]bool)
	entries, err := p.Entries()
	if err != nil {
		return nil, nodepost.ErrPending
	}
	for _, entry := range entries {
		if entry.Stage == nodepost.StageIntent {
			// A noSend action can have a wallet txid before Submit saves it.
			rows, err := nw.provider.TransactionEntity().Read().Reference().Equals(entry.Intent.Reference).IsOutgoing().Equals(true).Find(ctx)
			if err != nil {
				return nil, nodepost.ErrPending
			}
			for _, row := range rows {
				if row.TxID != nil {
					held[*row.TxID] = true
				}
			}
			continue
		}
		for _, candidate := range []*nodepost.Candidate{&entry.Original, entry.Replacement} {
			if candidate != nil && candidate.TxID != "" &&
				(entry.Stage != nodepost.StageSettled || candidate.TxID != entry.Outcome) {
				held[candidate.TxID] = true
			}
		}
	}
	return held, nil
}

type heldAdvertFundingKey struct{}

func (nw *NodeWallet) lockAdvertFundingSelection(ctx context.Context, args wdk.ValidCreateActionArgs) (context.Context, func(), error) {
	g := &nw.advertFunding
	// Submit takes the poster lock before SnapshotChange takes mu. Take the
	// journal snapshot in that order, and reject it if a submission crossed
	// the gap. A new submission cannot snapshot change during allocation.
	generation := g.generation.Load()
	held, err := nw.heldAdvertTransactions(ctx)
	if err != nil {
		return ctx, nil, err
	}
	g.mu.Lock()
	if generation != g.generation.Load() {
		g.mu.Unlock()
		return ctx, nil, nodepost.ErrPending
	}
	explicit := make(map[string]bool, len(args.Inputs)+len(args.Options.NoSendChange))
	for _, input := range args.Inputs {
		explicit[input.Outpoint.TxID] = true
	}
	for _, change := range args.Options.NoSendChange {
		explicit[change.TxID] = true
	}
	for id := range explicit {
		if held[id] {
			g.mu.Unlock()
			return ctx, nil, errAdvertOutputHeld
		}
		if g.poster.Load() == nil {
			continue
		}
		parked, err := nw.isParkedAdvertAction(ctx, id)
		if err != nil || parked {
			g.mu.Unlock()
			return ctx, nil, errAdvertOutputHeld
		}
	}
	if len(held) != 0 {
		ctx = context.WithValue(ctx, heldAdvertFundingKey{}, slices.Collect(maps.Keys(held)))
	}
	return ctx, g.mu.Unlock, nil
}

// Toolbox allocation queries the user UTXO index. Exclude held outputs from
// those queries so the allocator can still select eligible coins.
func registerAdvertFundingFilter(db *gorm.DB) error {
	return db.Callback().Query().Before("gorm:query").Register("anvil:held-advert-funding", func(tx *gorm.DB) {
		held, _ := tx.Statement.Context.Value(heldAdvertFundingKey{}).([]string)
		if len(held) == 0 || tx.Statement.Table != tx.NamingStrategy.TableName("UserUTXO") {
			return
		}
		tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Expr{
			SQL: "output_id NOT IN (SELECT o.id FROM ? AS o JOIN ? AS t ON t.id = o.transaction_id WHERE t.tx_id IN ?)",
			Vars: []any{clause.Table{Name: tx.NamingStrategy.TableName("Output")},
				clause.Table{Name: tx.NamingStrategy.TableName("Transaction")}, held},
		}}})
	})
}

func (nw *NodeWallet) checkAdvertSendWith(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	held, err := nw.heldAdvertTransactions(ctx)
	if err != nil {
		return errAdvertPostHeld
	}
	for _, id := range ids {
		automatic, err := nw.IsAutomaticAdvert(ctx, id)
		if held[id] || automatic || err != nil {
			return errAdvertPostHeld
		}
		parked, err := nw.isParkedAdvertAction(ctx, id)
		if parked || err != nil {
			return errAdvertOutputHeld
		}
	}
	if len(held) != 0 {
		known, err := nw.reconcileStore().KnownTxs(ctx, ids)
		if err != nil {
			return errAdvertPostHeld
		}
		for _, tx := range known {
			if tx != nil && len(tx.RawTx) != 0 && spendsHeldAdvert(tx.RawTx, held) {
				return errAdvertOutputHeld
			}
		}
	}
	return nil
}

func (nw *NodeWallet) checkAdvertProcess(ctx context.Context, args wdk.ProcessActionArgs) error {
	if err := nw.checkAdvertSendWith(ctx, primitives.TXIDHexStrings(args.SendWith).ToStringSlice()); err != nil {
		return err
	}
	if args.IsNoSend || args.TxID == nil {
		return nil
	}
	if err := nw.checkAdvertSendWith(ctx, []string{args.TxID.String()}); err != nil {
		return err
	}
	held, err := nw.heldAdvertTransactions(ctx)
	if err != nil {
		return err
	}
	if len(held) != 0 && len(args.RawTx) != 0 && spendsHeldAdvert(args.RawTx, held) {
		return errAdvertOutputHeld
	}
	return nil
}

func spendsHeldAdvert(raw []byte, held map[string]bool) bool {
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return true
	}
	for _, input := range tx.Inputs {
		if input.SourceTXID != nil && held[input.SourceTXID.String()] {
			return true
		}
	}
	return false
}
