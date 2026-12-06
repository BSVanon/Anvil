package wallet

import (
	"context"
	"encoding/hex"
	"fmt"
	"github.com/BSVanon/Anvil/internal/nodeaction"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type scanTarget struct {
	payment  *PaymentScript
	pending  map[string]PaymentScript
	identity bool
	bondHeld *uint64
	bondSats uint64
}

func (t scanTarget) paymentRecord(utxo wocUTXO) (PaymentScript, bool) {
	if t.payment != nil {
		return *t.payment, true
	}
	record, ok := t.pending[fmt.Sprintf("%s:%d", utxo.TxHash, utxo.TxPos)]
	return record, ok
}

func (t scanTarget) destination(utxo wocUTXO) (PaymentScript, string) {
	if record, ok := t.paymentRecord(utxo); ok {
		return record, EarningsBasket
	}
	if t.identity && t.bondHeld != nil && *t.bondHeld < t.bondSats && utxo.Value <= t.bondSats-*t.bondHeld {
		return PaymentScript{}, BondBasket
	}
	return PaymentScript{}, "default"
}

func (s *Scanner) scanAll(ctx context.Context) (*ScanResult, error) {
	identity, err := script.NewAddressFromPublicKey(s.identityKey.PubKey(), true)
	if err != nil {
		return nil, fmt.Errorf("derive address: %w", err)
	}
	identityLock, err := p2pkh.Lock(identity)
	if err != nil {
		return nil, fmt.Errorf("identity locking script: %w", err)
	}
	identityScript := hex.EncodeToString(*identityLock)
	records, err := s.paymentScripts.ScanCandidates(time.Now())
	if err != nil {
		return nil, fmt.Errorf("list issued payment scripts: %w", err)
	}
	pending := make(map[string]PaymentScript)
	for _, record := range records {
		if record.ScriptHex == identityScript && record.PendingTxID != "" {
			pending[fmt.Sprintf("%s:%d", record.PendingTxID, record.PendingVout)] = record
		}
	}
	bondHeld, err := s.basketSatoshis(ctx, BondBasket)
	if err != nil {
		return nil, err
	}
	result, err := s.scanAddress(ctx, identity.AddressString, scanTarget{
		identity: true, pending: pending, bondHeld: &bondHeld, bondSats: s.bondSats,
	})
	if err != nil {
		return nil, err
	}
	// Derived payee addresses are never logged: count only.
	s.logger.Info("scanner: derived payment targets", "count", len(records))
	seen := map[string]bool{identity.AddressString: true}
	for i := range records {
		record := &records[i]
		if record.ScriptHex == identityScript {
			continue
		}
		raw, err := hex.DecodeString(record.ScriptHex)
		if err != nil {
			continue
		}
		lockingScript := script.Script(raw)
		address, err := lockingScript.Address()
		if err != nil || seen[address.AddressString] {
			continue
		}
		seen[address.AddressString] = true
		part, err := s.scanAddress(ctx, address.AddressString, scanTarget{payment: record})
		if err != nil {
			return nil, err
		}
		mergeScanResults(result, part)
	}
	return result, nil
}

// ScanAddress retains the operator's explicit scan surface. Scanning the
// identity address uses the full pot policy; another address is imported as
// ordinary operator funding because it has no issued derivation record.
func (s *Scanner) ScanAddress(ctx context.Context, address string) (*ScanResult, error) {
	identity, err := script.NewAddressFromPublicKey(s.identityKey.PubKey(), true)
	if err != nil {
		return nil, fmt.Errorf("derive address: %w", err)
	}
	if address == identity.AddressString {
		return s.scanAll(ctx)
	}
	return s.scanAddress(ctx, address, scanTarget{})
}

func mergeScanResults(total, part *ScanResult) {
	total.UTXOsFound += part.UTXOsFound
	total.Internalized += part.Internalized
	total.AlreadyKnown += part.AlreadyKnown
	total.Errors += part.Errors
	total.TotalSatoshis += part.TotalSatoshis
	total.Details = append(total.Details, part.Details...)
}

// basketSatoshis sums every output of a basket, read in bounded pages
// (basket_pages.go).
func (s *Scanner) basketSatoshis(ctx context.Context, basket string) (uint64, error) {
	total, err := BasketSatoshis(ctx, s.inner, basket, "anvil-scanner")
	if err != nil {
		return 0, fmt.Errorf("list %s basket: %w", basket, err)
	}
	return total, nil
}

func (s *Scanner) importDefault(ctx context.Context, beef []byte, parsedTx *transaction.Transaction, utxo wocUTXO) error {
	outpoint := transaction.Outpoint{Txid: *parsedTx.TxID(), Index: utxo.TxPos}
	trustSelf := sdk.TrustSelfKnown
	car, err := s.inner.CreateAction(ctx, sdk.CreateActionArgs{
		Description: fmt.Sprintf("Import P2PKH UTXO %s:%d", utxo.TxHash[:16], utxo.TxPos),
		InputBEEF:   beef,
		Inputs: []sdk.CreateActionInput{{
			Outpoint: outpoint, InputDescription: "fund wallet from P2PKH", UnlockingScriptLength: 108,
		}},
		Labels:  []string{sweepLabel, nodeaction.Label},
		Options: &sdk.CreateActionOptions{TrustSelf: trustSelf},
	}, "anvil-scanner")
	if err != nil {
		return fmt.Errorf("create action: %w", err)
	}
	if car.SignableTransaction != nil {
		return s.signAndComplete(ctx, car, parsedTx, utxo)
	}
	return nil
}
