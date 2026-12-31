package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type scanTarget struct {
	payment     *PaymentScript
	pending     map[string]PaymentScript
	identity    bool
	bondHeld    *uint64
	bondSats    uint64
	checkLegacy bool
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
	identity, err := script.NewAddressFromPublicKey(s.identityKey.PubKey(), chainnet.Active().MainnetAddresses())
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
		identity: true, pending: pending, bondHeld: &bondHeld, bondSats: s.bondSats, checkLegacy: true,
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
		// IsP2PKH first: p2pkh.Decode checks only the length and can panic on
		// a malformed 25-byte script; the guard skips what Address() refused.
		if !lockingScript.IsP2PKH() {
			continue
		}
		address := p2pkh.Decode(&lockingScript, chainnet.Active().MainnetAddresses())
		if address == nil || seen[address.AddressString] {
			continue
		}
		seen[address.AddressString] = true
		part, err := s.scanAddress(ctx, address.AddressString, scanTarget{payment: record})
		if err != nil {
			return nil, err
		}
		mergeScanResults(result, part)
	}
	invoices, err := s.invoiceTargets()
	if err != nil {
		return nil, err
	}
	for _, invoice := range invoices {
		if seen[invoice.address] {
			continue
		}
		seen[invoice.address] = true
		part, err := s.scanAddress(ctx, invoice.address, scanTarget{payment: &invoice.payment})
		if err != nil {
			return nil, err
		}
		mergeScanResults(result, part)
	}
	return result, nil
}

// ScanAddress retains the operator's explicit scan surface. Scanning the
// identity address uses the full pot policy; an invoice address has its own
// signing instructions.
func (s *Scanner) ScanAddress(ctx context.Context, address string) (*ScanResult, error) {
	identity, err := script.NewAddressFromPublicKey(s.identityKey.PubKey(), chainnet.Active().MainnetAddresses())
	if err != nil {
		return nil, fmt.Errorf("derive address: %w", err)
	}
	if address == identity.AddressString {
		return s.scanAll(ctx)
	}
	invoices, err := s.invoiceTargets()
	if err != nil {
		return nil, err
	}
	for _, invoice := range invoices {
		if invoice.address == address {
			return s.scanAddress(ctx, address, scanTarget{payment: &invoice.payment, checkLegacy: true})
		}
	}
	return s.scanAddress(ctx, address, scanTarget{checkLegacy: true})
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

var errSweepFailed = errors.New("wallet sweep failed")

func (s *Scanner) importDefault(ctx context.Context, beef []byte, parsedTx *transaction.Transaction, utxo wocUTXO) error {
	outpoint := transaction.Outpoint{Txid: *parsedTx.TxID(), Index: utxo.TxPos}
	key := outpointKey(utxo.TxHash, utxo.TxPos)
	abortAction := s.inner.AbortAction
	if s.abortAction != nil {
		abortAction = s.abortAction
	}
	trustSelf := sdk.TrustSelfKnown
	acceptDelayed := false
	createAction := s.inner.CreateAction
	if s.createAction != nil {
		createAction = s.createAction
	}
	car, err := createAction(ctx, sdk.CreateActionArgs{
		Description: sweepDescription(utxo.TxHash, utxo.TxPos),
		InputBEEF:   beef,
		Inputs: []sdk.CreateActionInput{{
			Outpoint: outpoint, InputDescription: "fund wallet from P2PKH", UnlockingScriptLength: 108,
		}},
		Labels:  []string{sweepLabel, nodeaction.Label},
		Options: &sdk.CreateActionOptions{TrustSelf: trustSelf, AcceptDelayedBroadcast: &acceptDelayed},
	}, "anvil-scanner")
	if err != nil {
		return fmt.Errorf("%w: create action: %w", errSweepFailed, err)
	}
	if car.SignableTransaction != nil {
		if err := s.signAndComplete(ctx, car, parsedTx, utxo); err != nil {
			// CreateAction recognized the legacy stored output as a provided,
			// known input and reserved it in the same transaction that saved the
			// unsigned action. Abort restores that output before this scan reports
			// failure, so a later scan can retry it.
			aborted, abortErr := abortAction(context.WithoutCancel(ctx), sdk.AbortActionArgs{
				Reference: car.SignableTransaction.Reference,
			}, "anvil-scanner")
			released := false
			if abortErr != nil || aborted == nil || !aborted.Aborted {
				var releaseErr error
				released, releaseErr = s.defaultOutputs.ReleaseSweepReservation(context.WithoutCancel(ctx), car.SignableTransaction.Reference, false)
				if releaseErr != nil {
					return fmt.Errorf("%w: sign action: %w (release failed: %v)", errSweepFailed, err, releaseErr)
				}
			}
			if !released && (abortErr != nil || aborted == nil || !aborted.Aborted) {
				if s.failedSweepAborts == nil {
					s.failedSweepAborts = make(map[string][]byte)
				}
				s.failedSweepAborts[key] = append([]byte(nil), car.SignableTransaction.Reference...)
			}
			if abortErr != nil && !released {
				return fmt.Errorf("%w: sign action: %w (abort failed: %v)", errSweepFailed, err, abortErr)
			}
			if !released && (aborted == nil || !aborted.Aborted) {
				return fmt.Errorf("%w: sign action: %w (abort refused)", errSweepFailed, err)
			}
			return fmt.Errorf("%w: %w", errSweepFailed, err)
		}
	}
	return nil
}

func (s *Scanner) recoverFailedSweepAborts(ctx context.Context) error {
	if len(s.failedSweepAborts) == 0 {
		return nil
	}
	abortAction := s.inner.AbortAction
	if s.abortAction != nil {
		abortAction = s.abortAction
	}
	for key, reference := range s.failedSweepAborts {
		if _, err := abortAction(context.WithoutCancel(ctx), sdk.AbortActionArgs{Reference: reference}, "anvil-scanner"); err != nil {
			return fmt.Errorf("recover prior unsigned action: %w", err)
		}
		if _, err := s.defaultOutputs.ReleaseSweepReservation(context.WithoutCancel(ctx), reference, true); err != nil {
			return fmt.Errorf("recover prior unsigned reservation: %w", err)
		}
		delete(s.failedSweepAborts, key)
	}
	return nil
}
