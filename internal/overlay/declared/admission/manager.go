// Package admission evaluates validated declared-topic admission rules.
package admission

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	maxLockingScriptBytes = 4 << 20
	maxCryptoChecks       = 64
)

var (
	errCanceled       = errors.New("declared admission canceled")
	errNilContext     = &errclass.FixedClass{Class: "lookup_admission_context", Message: "declared admission context is nil"}
	errNilDeclaration = errors.New("declared admission declaration is nil")
	errNilTransaction = errors.New("declared admission transaction is nil")
	errNilBEEF        = errors.New("declared admission BEEF is nil")
	errNilTxID        = errors.New("declared admission transaction id is nil")
	errTxNotFound     = errors.New("declared admission transaction is absent from BEEF")
	errPanic          = &errclass.FixedClass{Class: "panic", Message: "declared admission recovered a panic"}
	errCryptoLimit    = &errclass.FixedClass{Class: "lookup_admission_limit", Message: "declared admission crypto limit reached"}
)

// TopicManager is a canonical topic manager backed by one validated
// declaration. The declaration must not be mutated after construction.
type TopicManager struct {
	declaration *declared.Declaration
	metadata    *overlay.MetaData
	verifier    signatureVerifier
	logger      *slog.Logger
	admit       func() error
	network     NetworkCheck
	sidecars    *sidecar.Registry
	prepare     func(context.Context, *chainhash.Hash, []uint32, []*transaction.Outpoint) error
}

type signatureVerifier interface {
	VerifySignature(context.Context, wallet.VerifySignatureArgs, string) (*wallet.VerifySignatureResult, error)
	GetPublicKey(context.Context, wallet.GetPublicKeyArgs, string) (*wallet.GetPublicKeyResult, error)
}

// NewTopicManager builds a canonical topic manager from a validated
// declaration. An optional logger receives only fixed-text panic reports.
func NewTopicManager(declaration *declared.Declaration, logger ...*slog.Logger) *TopicManager {
	manager := &TopicManager{declaration: declaration}
	if len(logger) != 0 {
		manager.logger = logger[0]
	}
	if declaration != nil {
		meta := declaration.Metadata
		manager.metadata = &overlay.MetaData{
			Name:        meta.Name,
			Description: meta.ShortDescription,
		}
		if meta.IconURL != nil {
			manager.metadata.Icon = *meta.IconURL
		}
		if meta.Version != nil {
			manager.metadata.Version = *meta.Version
		}
		if meta.InformationURL != nil {
			manager.metadata.InfoUrl = *meta.InformationURL
		}
	}
	manager.verifier, _ = wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypeAnyone})
	return manager
}

// SetAdmissionCheck installs node policy that must pass after declaration
// evaluation but before any matching output is returned to the engine.
func (m *TopicManager) SetAdmissionCheck(check func() error) { m.admit = check }

// SetNetworkCheck installs the separate network-acceptance policy hook. It is
// consulted only by declarations that opt into network_accepted admission.
func (m *TopicManager) SetNetworkCheck(check NetworkCheck) { m.network = check }

// SetTransitionIntent installs the durability fence that must complete before
// admitted outputs or removable inputs are returned to the engine.
func (m *TopicManager) SetTransitionIntent(prepare func(context.Context, *chainhash.Hash, []uint32, []*transaction.Outpoint) error) {
	m.prepare = prepare
}

var _ engine.TopicManager = (*TopicManager)(nil)

// IdentifyAdmissibleOutputs evaluates the transaction named by txid.
func (m *TopicManager) IdentifyAdmissibleOutputs(
	ctx context.Context,
	beef *transaction.Beef,
	txid *chainhash.Hash,
	previousCoins []uint32,
) (instructions overlay.AdmittanceInstructions, err error) {
	defer m.recoverPanic(&err)
	if ctx == nil {
		return instructions, errNilContext
	}
	if err := contextError(ctx); err != nil {
		return instructions, err
	}
	if beef == nil {
		return instructions, errNilBEEF
	}
	if txid == nil {
		return instructions, errNilTxID
	}
	tx := beef.FindTransactionByHash(txid)
	if tx == nil {
		return instructions, errTxNotFound
	}
	matches, matchingOutputs, evalErr := m.evaluateAdmission(ctx, tx)
	if evalErr != nil {
		return instructions, evalErr
	}
	if len(matches) != 0 {
		if m.declaration.Admission.Scan == "single_match" && matchingOutputs > 1 {
			return instructions, ErrTopicMultipleMatches
		}
		if maximum := m.declaration.Admission.MaxTxBEEFBytes; maximum != nil {
			stored, err := anvilstorage.StorableBEEFBytes(beef, nil)
			if err != nil {
				return instructions, fmt.Errorf("declared admission: serialize stored BEEF: %w", err)
			}
			if uint64(len(stored)) > *maximum {
				return instructions, ErrTopicTxBEEFTooLarge
			}
		}
		markBEEFCapMatch(ctx, m.declaration.Manager)
		if m.admit != nil {
			if err := m.admit(); err != nil {
				return instructions, err
			}
		}
	}
	instructions.OutputsToAdmit = matchTargets(matches)
	if m.sidecars != nil && (len(instructions.OutputsToAdmit) != 0 || len(previousCoins) != 0) && !isInputDiscovery(ctx) {
		instructions.OutputsToAdmit, err = m.sidecars.AdmitOutputs(ctx, m.declaration.Manager, beef, txid, instructions.OutputsToAdmit)
		if err != nil {
			return overlay.AdmittanceInstructions{}, err
		}
	}
	hasNetworkWork := len(instructions.OutputsToAdmit) != 0 || (len(matches) != 0 && len(previousCoins) != 0)
	if hasNetworkWork && m.declaration.Admission.AdmitOn == "network_accepted" && !provenance.IsAdmissionDryRun(ctx) {
		if m.network == nil {
			return overlay.AdmittanceInstructions{}, ErrNetworkUnconfirmed
		}
		if err := networkCheckAfterFilters(ctx, txid, func() error { return m.network(ctx, beef, txid) }); err != nil {
			return overlay.AdmittanceInstructions{}, err
		}
	}
	if err := CompleteSubmitFilter(ctx, m.declaration.Manager); err != nil {
		return overlay.AdmittanceInstructions{}, err
	}
	var removals []*transaction.Outpoint
	if m.declaration.Admission.SpentInputs == "retain" {
		instructions.CoinsToRetain = append([]uint32(nil), previousCoins...)
	} else {
		instructions.CoinsRemoved = append([]uint32(nil), previousCoins...)
		if len(previousCoins) != 0 && len(instructions.OutputsToAdmit) == 0 {
			// The upstream propagation gate distinguishes an empty retention
			// list from nil. This marks a pure removal as relevant while a
			// no-op remains nil.
			instructions.CoinsToRetain = []uint32{}
		}
		if m.prepare != nil {
			removals = make([]*transaction.Outpoint, 0, len(previousCoins))
			for _, vin := range previousCoins {
				if int(vin) >= len(tx.Inputs) || tx.Inputs[vin].SourceTXID == nil {
					return overlay.AdmittanceInstructions{}, errNilTransaction
				}
				removals = append(removals, &transaction.Outpoint{
					Txid: *tx.Inputs[vin].SourceTXID, Index: tx.Inputs[vin].SourceTxOutIndex,
				})
			}
		}
	}
	if m.prepare != nil && (len(instructions.OutputsToAdmit) != 0 || len(removals) != 0) {
		if err := m.prepare(ctx, txid, instructions.OutputsToAdmit, removals); err != nil {
			return overlay.AdmittanceInstructions{}, err
		}
	}
	return instructions, nil
}

// IdentifyNeededInputs reports that declared rules need no extra ancestors.
func (*TopicManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}

// GetDocumentation returns the declaration documentation.
func (m *TopicManager) GetDocumentation() string {
	if m == nil || m.declaration == nil {
		return ""
	}
	return m.declaration.Documentation
}

// GetMetaData returns a copy of the declaration metadata.
func (m *TopicManager) GetMetaData() *overlay.MetaData {
	if m == nil || m.metadata == nil {
		return nil
	}
	copy := *m.metadata
	return &copy
}

// Extract returns the captures of the match whose admit target is vout,
// the lowest declaration-order rule winning, from the same evaluation
// IdentifyAdmissibleOutputs runs. ok is false when nothing admits vout.
func (m *TopicManager) Extract(ctx context.Context, tx *transaction.Transaction, vout uint32) (captures declared.Captures, ok bool, err error) {
	defer m.recoverPanic(&err)
	if ctx == nil {
		return captures, false, errNilContext
	}
	if err := contextError(ctx); err != nil {
		return captures, false, err
	}
	matches, err := m.evaluate(ctx, tx)
	if err != nil {
		return captures, false, err
	}
	for _, match := range matches {
		if match.target == vout {
			return match.captures, true, nil
		}
	}
	return captures, false, nil
}

type admittedMatch struct {
	target   uint32
	source   uint32
	rule     int
	captures declared.Captures
}

type evaluation struct {
	manager     *TopicManager
	ctx         context.Context
	tx          *transaction.Transaction
	cryptoCount int
}

func (m *TopicManager) evaluate(ctx context.Context, tx *transaction.Transaction) ([]admittedMatch, error) {
	matches, _, err := m.evaluateAdmission(ctx, tx)
	return matches, err
}

func (m *TopicManager) evaluateAdmission(ctx context.Context, tx *transaction.Transaction) ([]admittedMatch, int, error) {
	if m == nil || m.declaration == nil {
		return nil, 0, errNilDeclaration
	}
	if tx == nil {
		return nil, 0, errNilTransaction
	}
	state := evaluation{manager: m, ctx: ctx, tx: tx}
	winners := make([]admittedMatch, len(tx.Outputs))
	won := make([]bool, len(tx.Outputs))
	winnerCount := 0
	matchingOutputs := 0
	stop := false
	for source, output := range tx.Outputs {
		if err := contextError(ctx); err != nil {
			return nil, 0, err
		}
		if output == nil || output.LockingScript == nil || len(*output.LockingScript) > maxLockingScriptBytes {
			continue
		}
		sourceMatched := false
		for ruleIndex := range m.declaration.Admission.Rules {
			match, matched, err := state.matchRule(uint32(source), ruleIndex)
			if errors.Is(err, errCryptoLimit) {
				stop = true
				break
			}
			if err != nil {
				return nil, 0, err
			}
			if matched {
				sourceMatched = true
				winner, exists := winners[match.target], won[match.target]
				if !exists || match.rule < winner.rule || match.rule == winner.rule && match.source < winner.source {
					winners[match.target] = match
					if !exists {
						won[match.target] = true
						winnerCount++
					}
				}
			}
			if state.cryptoCount >= maxCryptoChecks || matched && m.declaration.Admission.Scan == "first_match" {
				stop = true
				break
			}
		}
		if sourceMatched {
			matchingOutputs++
		}
		if stop {
			break
		}
	}
	matches := make([]admittedMatch, 0, winnerCount)
	for vout, match := range winners {
		if won[vout] {
			matches = append(matches, match)
		}
	}
	if err := contextError(ctx); err != nil {
		return nil, 0, err
	}
	return matches, matchingOutputs, nil
}

func (m *TopicManager) recoverPanic(err *error) {
	if recover() == nil {
		return
	}
	if m != nil && m.logger != nil {
		m.logger.Error("declared admission recovered a panic")
	}
	*err = errPanic
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errCanceled, err)
	}
	return nil
}

func matchTargets(matches []admittedMatch) []uint32 {
	if len(matches) == 0 {
		return nil
	}
	targets := make([]uint32, len(matches))
	for i := range matches {
		targets[i] = matches[i].target
	}
	return targets
}
