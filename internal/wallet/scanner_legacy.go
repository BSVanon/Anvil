package wallet

import (
	"context"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type minedSpendProofs interface {
	MerklePath(context.Context, string) (*wdk.MerklePathResult, error)
}

// SetScanSpendChecker supplies the shared spent providers before auto-scan
// starts. The wallet checks the spender's mining proof against local headers.
func (nw *NodeWallet) SetScanSpendChecker(spends SpendChecker) {
	if nw.scanner != nil {
		nw.scanner.legacySpends = spends
		nw.scanner.legacyProofs = nw.services
	}
}

type LegacyScanState string

const (
	LegacyScanUnknown   LegacyScanState = "unknown"
	LegacyScanIdentity  LegacyScanState = "unspent_identity"
	LegacyScanElsewhere LegacyScanState = "unspent_elsewhere"
	LegacyScanSpent     LegacyScanState = "spent"
)

type LegacyScanDetail struct {
	Outpoint string          `json:"outpoint"`
	Address  string          `json:"address,omitempty"`
	State    LegacyScanState `json:"state"`
}

// legacyScanDetails is the opt-in doctor view on the operator-only summary.
// Spend evidence is read-only here and bounded independently of the scan.
func (nw *NodeWallet) legacyScanDetails(ctx context.Context) []LegacyScanDetail {
	s := nw.scanner
	if s == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	rows, err := legacyScannedRows(ctx, s.defaultOutputs)
	if err != nil {
		return nil
	}
	identity, err := script.NewAddressFromPublicKey(s.identityKey.PubKey(), chainnet.Active().MainnetAddresses())
	if err != nil {
		return nil
	}
	details := make([]LegacyScanDetail, 0, min(len(rows), 20))
	for _, row := range rows[:cap(details)] {
		details = append(details, s.checkLegacyScan(ctx, row, identity.AddressString))
	}
	return details
}

func legacyScanAddress(row *entity.Output) string {
	lock := script.Script(row.LockingScript)
	// IsP2PKH first: p2pkh.Decode checks only the length and can panic on a
	// malformed 25-byte script.
	if !lock.IsP2PKH() {
		return ""
	}
	if address := p2pkh.Decode(&lock, chainnet.Active().MainnetAddresses()); address != nil {
		return address.AddressString
	}
	return ""
}

func (s *Scanner) checkLegacyScan(ctx context.Context, row *entity.Output, identity string) LegacyScanDetail {
	detail := LegacyScanDetail{
		Outpoint: outpointKey(*row.TxID, row.Vout), Address: legacyScanAddress(row), State: LegacyScanUnknown,
	}
	if s.legacySpends == nil {
		return detail
	}
	ctx, cancel := context.WithTimeout(logquiet.With(ctx), 12*time.Second)
	defer cancel()
	result, err := s.legacySpends.CheckDetailed(ctx, fmt.Sprintf("%s_%d", *row.TxID, row.Vout))
	if err != nil {
		return detail
	}
	switch {
	case result.Status == spendwatch.StatusSpent && result.SpentBy != nil && result.SpentBy.TxID != "" && s.legacyProofs != nil:
		// The provider has identified a script-verified spend. A proof
		// against local headers, rather than the provider's mined flag,
		// is what permits relinquishing the record.
		proof, err := s.legacyProofs.MerklePath(ctx, result.SpentBy.TxID)
		if err == nil && proof != nil && proof.MerklePath != nil {
			detail.State = LegacyScanSpent
		}
	case result.Status == spendwatch.StatusUnspent && detail.Address != "":
		detail.State = LegacyScanElsewhere
		if detail.Address == identity {
			detail.State = LegacyScanIdentity
		}
	}
	return detail
}

func (s *Scanner) reconcileLegacyScans(ctx context.Context, address string, listed []wocUTXO, all bool) error {
	store, ok := s.defaultOutputs.(providerDefaultOutputStore)
	if !ok || s.legacySpends == nil {
		return nil
	}
	rows, err := legacyScannedRows(ctx, store)
	if err != nil {
		return err
	}
	unspent := make(map[string]bool, len(listed))
	for _, coin := range listed {
		unspent[outpointKey(coin.TxHash, coin.TxPos)] = true
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if (!all && legacyScanAddress(row) != address) || unspent[outpointKey(*row.TxID, row.Vout)] {
			continue
		}
		if s.checkLegacyScan(ctx, row, address).State != LegacyScanSpent {
			continue
		}
		s.pots.Lock()
		err := store.relinquishLegacyScan(ctx, row)
		s.pots.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// The toolbox's outpoint-based RelinquishOutput can unlink a different
// storage row if an outpoint has duplicates. Compare the observed legacy
// row and the absent funding index in the same statement as the unlink.
func (s providerDefaultOutputStore) relinquishLegacyScan(ctx context.Context, row *entity.Output) error {
	db := s.provider.Database.DB.WithContext(ctx)
	outputs := db.NamingStrategy.TableName("Output")
	utxos := db.NamingStrategy.TableName("UserUTXO")
	indexed := db.Table(utxos).Select("output_id").Where("output_id = ?", row.ID)
	return db.Table(outputs).
		Where("id = ? AND user_id = ? AND basket_name = ? AND custom_instructions = ?",
			row.ID, row.UserID, wdk.BasketNameForChange, *row.CustomInstructions).
		Where("spendable = ? AND spent_by IS NULL AND id NOT IN (?)", true, indexed).
		Update("basket_name", nil).Error
}
