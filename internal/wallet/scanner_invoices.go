package wallet

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/syndtr/goleveldb/leveldb/util"
)

type invoiceScanTarget struct {
	address string
	payment PaymentScript
}

// invoiceTargets reads the numeric invoice keys in the shared LevelDB. Only
// recipient-derived invoices are eligible for import into the earnings pot.
func (s *Scanner) invoiceTargets() ([]invoiceScanTarget, error) {
	if s.paymentScripts == nil || s.paymentScripts.db == nil {
		return nil, nil
	}
	iter := s.paymentScripts.db.NewIterator(&util.Range{Start: []byte("0"), Limit: []byte(":")}, nil)
	defer iter.Release()
	var targets []invoiceScanTarget
	for iter.Next() {
		if _, err := strconv.Atoi(string(iter.Key())); err != nil {
			continue
		}
		var inv Invoice
		if err := json.Unmarshal(iter.Value(), &inv); err != nil {
			return nil, fmt.Errorf("decode stored invoice: %w", err)
		}
		if inv.DerivationVersion != recipientInvoiceDerivation {
			continue
		}
		lock, err := invoiceLock(inv.Address)
		if err != nil {
			return nil, fmt.Errorf("invalid stored invoice address")
		}
		counterparty := inv.Counterparty
		if counterparty == "" {
			counterparty = "anyone"
		}
		targets = append(targets, invoiceScanTarget{
			address: inv.Address,
			payment: PaymentScript{
				ScriptHex: hex.EncodeToString(*lock), Protocol: invoiceProtocol,
				KeyID: inv.KeyID, Counterparty: counterparty,
			},
		})
	}
	return targets, iter.Error()
}
