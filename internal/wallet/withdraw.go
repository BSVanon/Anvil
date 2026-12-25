package wallet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/nodeaction"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	feemodel "github.com/bsv-blockchain/go-sdk/transaction/fee_model"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	withdrawOriginator = "earnings-withdrawal"
	withdrawDustFloor  = uint64(40)
)

var withdrawalDestinationProtocol = sdk.Protocol{SecurityLevel: 2, Protocol: "earnings withdrawal"}

type WithdrawRequest struct {
	Address   string
	PublicKey string
}

type WithdrawResult struct {
	TxID                  string                           `json:"txid"`
	Satoshis              uint64                           `json:"satoshis"`
	FeeSatoshis           uint64                           `json:"fee_satoshis"`
	Destination           string                           `json:"destination"`
	DestinationDerivation *WithdrawalDestinationDerivation `json:"destination_derivation,omitempty"`
	Source                string                           `json:"source"`
}

// WithdrawalDestinationDerivation is the public BRC-42 information the
// operator needs to derive the private key for a public-key withdrawal.
type WithdrawalDestinationDerivation struct {
	Protocol          sdk.Protocol `json:"protocol"`
	KeyID             string       `json:"key_id"`
	SenderIdentityKey string       `json:"sender_identity_key"`
}

// withdrawalDraft is what CreateAction reserved for one withdrawal, chosen and
// created under the pots lock.
type withdrawalDraft struct {
	created               *sdk.CreateActionResult
	source                sdk.Output
	derivation            EarningsDerivation
	fee                   uint64
	lockingScript         []byte
	destination           string
	destinationDerivation *WithdrawalDestinationDerivation
}

// Withdraw spends exactly one earnings output into one destination output.
// The pots lock covers source selection and CreateAction only: once the
// action exists, the source is reserved in the wallet and the scanner knows
// it (spent_outpoints.go), so the signing, the synchronous send and any abort
// run outside the lock, and a gate insertion never waits on the network. The
// withdraw mutex (pots_lock.go) keeps one withdrawal at a time to the end.
func (nw *NodeWallet) Withdraw(ctx context.Context, request WithdrawRequest) (*WithdrawResult, error) {
	nw.pots.LockWithdraw()
	defer nw.pots.UnlockWithdraw()
	draft, err := nw.createWithdrawal(ctx, request)
	if err != nil {
		return nil, err
	}
	created, source, derivation, fee, lockingScript := draft.created, draft.source, draft.derivation, draft.fee, draft.lockingScript
	destination, destinationDerivation := draft.destination, draft.destinationDerivation
	amount := source.Satoshis - fee
	acceptDelayed := false
	abort := func() {
		_, _ = nw.inner.AbortAction(context.WithoutCancel(ctx), sdk.AbortActionArgs{Reference: created.SignableTransaction.Reference}, withdrawOriginator)
	}
	tx, err := transaction.NewTransactionFromBEEF(created.SignableTransaction.Tx)
	if err != nil {
		abort()
		return nil, fmt.Errorf("read withdrawal: %w", err)
	}
	if len(tx.Inputs) != 1 || len(tx.Outputs) != 1 || tx.Inputs[0].SourceTXID == nil ||
		!tx.Inputs[0].SourceTXID.Equal(source.Outpoint.Txid) || tx.Inputs[0].SourceTxOutIndex != source.Outpoint.Index ||
		tx.Outputs[0].Satoshis != amount || tx.Outputs[0].LockingScript == nil || !bytes.Equal(*tx.Outputs[0].LockingScript, lockingScript) {
		abort()
		return nil, errors.New("the wallet tried to add an input, change, or alter the withdrawal")
	}
	tx.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: source.Satoshis, LockingScript: script.NewFromBytes(source.LockingScript)})
	unlocking, err := nw.signEarningsInput(ctx, tx, source.LockingScript, derivation)
	if err != nil {
		abort()
		return nil, err
	}
	signed, err := nw.inner.SignAction(ctx, sdk.SignActionArgs{
		Reference: created.SignableTransaction.Reference,
		Spends:    map[uint32]sdk.SignActionSpend{0: {UnlockingScript: unlocking}},
		Options:   &sdk.SignActionOptions{AcceptDelayedBroadcast: &acceptDelayed},
	}, withdrawOriginator)
	if err != nil {
		return nil, err
	}
	txid := signed.Txid.String()
	if txid == zeroTxID && len(signed.Tx) > 0 {
		if parsed, parseErr := transaction.NewTransactionFromBEEF(signed.Tx); parseErr == nil {
			txid = parsed.TxID().String()
		}
	}
	return &WithdrawResult{
		TxID: txid, Satoshis: amount, FeeSatoshis: fee, Destination: destination,
		DestinationDerivation: destinationDerivation,
		Source:                fmt.Sprintf("%s:%d", source.Outpoint.Txid.String(), source.Outpoint.Index),
	}, nil
}

// createWithdrawal picks the source and creates the withdrawal action under
// the pots lock, so no scanner pass or gate insertion changes a pot between
// the read of the earnings basket and the reservation of the source.
func (nw *NodeWallet) createWithdrawal(ctx context.Context, request WithdrawRequest) (*withdrawalDraft, error) {
	nw.pots.Lock()
	defer nw.pots.Unlock()
	lockingScript, destination, destinationDerivation, err := nw.withdrawDestination(ctx, request)
	if err != nil {
		return nil, err
	}
	source, derivation, fee, err := nw.withdrawalSource(ctx, lockingScript)
	if err != nil {
		return nil, err
	}
	amount := source.Satoshis - fee
	randomize := false
	acceptDelayed := false
	signAndProcess := false
	created, err := nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
		Description: "Withdraw one earnings output",
		Inputs: []sdk.CreateActionInput{{
			Outpoint: source.Outpoint, InputDescription: "one isolated earnings output", UnlockingScriptLength: 106,
		}},
		Outputs: []sdk.CreateActionOutput{{
			LockingScript: lockingScript, Satoshis: amount, OutputDescription: "operator withdrawal",
		}},
		// The label lets the scanner list the earnings outpoints withdrawals spent.
		Labels:  []string{withdrawOriginator, nodeaction.Label},
		Options: &sdk.CreateActionOptions{RandomizeOutputs: &randomize, AcceptDelayedBroadcast: &acceptDelayed, SignAndProcess: &signAndProcess},
	}, withdrawOriginator)
	if err != nil {
		return nil, err
	}
	if created == nil {
		return nil, errors.New("the wallet did not create a withdrawal")
	}
	if created.SignableTransaction == nil {
		return nil, errors.New("the wallet did not return an isolated signable withdrawal")
	}
	return &withdrawalDraft{
		created: created, source: source, derivation: derivation, fee: fee,
		lockingScript: lockingScript, destination: destination, destinationDerivation: destinationDerivation,
	}, nil
}

const zeroTxID = "0000000000000000000000000000000000000000000000000000000000000000"

// withdrawalSource reads the earnings basket in bounded pages and returns the
// first output that carries valid signing instructions and covers its fee and
// the dust floor, with its derivation and fee. Smaller or unsignable earnings
// are passed over, not spent; the refusal names the first reason met.
func (nw *NodeWallet) withdrawalSource(ctx context.Context, destination []byte) (sdk.Output, EarningsDerivation, uint64, error) {
	held, err := nw.heldAdvertTransactions(ctx)
	if err != nil {
		return sdk.Output{}, EarningsDerivation{}, 0, err
	}
	includeCustom := true
	var (
		source     sdk.Output
		derivation EarningsDerivation
		fee        uint64
		found      bool
		refusal    error
	)
	refuse := func(reason error) bool {
		if refusal == nil {
			refusal = reason
		}
		return true
	}
	err = EachOutput(ctx, nw.inner, sdk.ListOutputsArgs{
		Basket: EarningsBasket, Include: sdk.OutputIncludeLockingScripts, IncludeCustomInstructions: &includeCustom,
	}, withdrawOriginator, func(output sdk.Output) bool {
		if held[output.Outpoint.Txid.String()] {
			return true
		}
		if len(output.LockingScript) == 0 || output.CustomInstructions == "" {
			return refuse(errors.New("the earnings output has no signing instructions"))
		}
		outputFee, feeErr := withdrawalFee(output, destination)
		if feeErr != nil {
			return refuse(feeErr)
		}
		if output.Satoshis <= outputFee || output.Satoshis-outputFee < withdrawDustFloor {
			return refuse(errors.New("the earnings output is too small for its fee and dust floor"))
		}
		decrypted, decryptErr := DecryptEarningsDerivation(ctx, nw.inner, output.CustomInstructions, withdrawOriginator)
		if decryptErr != nil {
			return refuse(errors.New("the earnings output has invalid signing instructions"))
		}
		source, derivation, fee, found = output, decrypted, outputFee, true
		return false
	})
	switch {
	case err != nil:
		return sdk.Output{}, EarningsDerivation{}, 0, err
	case found:
		return source, derivation, fee, nil
	case refusal != nil:
		return sdk.Output{}, EarningsDerivation{}, 0, refusal
	default:
		return sdk.Output{}, EarningsDerivation{}, 0, errors.New("the earnings pot is empty")
	}
}

func withdrawalFee(source sdk.Output, destination []byte) (uint64, error) {
	dummy, err := ec.NewPrivateKey()
	if err != nil {
		return 0, err
	}
	template, err := p2pkh.Unlock(dummy, nil)
	if err != nil {
		return 0, err
	}
	tx := transaction.NewTransaction()
	input := &transaction.TransactionInput{
		SourceTXID: &source.Outpoint.Txid, SourceTxOutIndex: source.Outpoint.Index,
		SequenceNumber: transaction.DefaultSequenceNumber, UnlockingScriptTemplate: template,
	}
	input.SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: source.Satoshis, LockingScript: script.NewFromBytes(source.LockingScript)})
	tx.AddInput(input)
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: source.Satoshis, LockingScript: script.NewFromBytes(destination)})
	return (&feemodel.SatoshisPerKilobyte{Satoshis: 100}).ComputeFee(tx)
}

func (nw *NodeWallet) signEarningsInput(ctx context.Context, tx *transaction.Transaction, sourceScript []byte, derivation EarningsDerivation) ([]byte, error) {
	flag := sighash.AllForkID
	digest, err := tx.CalcInputSignatureHash(0, flag)
	if err != nil {
		return nil, err
	}
	var publicKey *ec.PublicKey
	var signature *ec.Signature
	if derivation.Protocol.Protocol == "identity payment" {
		if nw.scanner == nil || nw.scanner.identityKey == nil {
			return nil, errors.New("the wallet identity key is unavailable")
		}
		publicKey = nw.scanner.identityKey.PubKey()
		signature, err = nw.scanner.identityKey.Sign(digest)
	} else {
		counterparty, err := earningsCounterparty(derivation.Counterparty)
		if err != nil {
			return nil, err
		}
		args := sdk.EncryptionArgs{ProtocolID: derivation.Protocol, KeyID: derivation.KeyID, Counterparty: counterparty}
		forSelf := true
		key, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{EncryptionArgs: args, ForSelf: &forSelf}, withdrawOriginator)
		if err != nil || key == nil || key.PublicKey == nil {
			return nil, errors.New("the wallet could not derive the earnings public key")
		}
		publicKey = key.PublicKey
		signed, err := nw.inner.CreateSignature(ctx, sdk.CreateSignatureArgs{EncryptionArgs: args, HashToDirectlySign: digest}, withdrawOriginator)
		if err != nil || signed == nil || signed.Signature == nil {
			return nil, errors.New("the wallet could not sign the earnings output")
		}
		signature = signed.Signature
	}
	address, err := script.NewAddressFromPublicKey(publicKey, chainnet.Active().MainnetAddresses())
	if err != nil {
		return nil, err
	}
	want, err := p2pkh.Lock(address)
	if err != nil || !bytes.Equal(*want, sourceScript) {
		return nil, errors.New("the signing key does not match the earnings output")
	}
	unlock := &script.Script{}
	sigBytes := append(signature.Serialize(), byte(flag))
	if err := unlock.AppendPushData(sigBytes); err != nil {
		return nil, err
	}
	if err := unlock.AppendPushData(publicKey.Compressed()); err != nil {
		return nil, err
	}
	return unlock.Bytes(), nil
}

func earningsCounterparty(value string) (sdk.Counterparty, error) {
	if value == "anyone" {
		return sdk.Counterparty{Type: sdk.CounterpartyTypeAnyone}, nil
	}
	if value == "self" {
		return sdk.Counterparty{Type: sdk.CounterpartyTypeSelf}, nil
	}
	publicKey, err := ec.PublicKeyFromString(value)
	if err != nil {
		return sdk.Counterparty{}, errors.New("invalid earnings counterparty")
	}
	return sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: publicKey}, nil
}

func (nw *NodeWallet) withdrawDestination(ctx context.Context, request WithdrawRequest) ([]byte, string, *WithdrawalDestinationDerivation, error) {
	if (request.Address == "") == (request.PublicKey == "") {
		return nil, "", nil, errors.New("provide exactly one destination address or public key")
	}
	if request.Address != "" {
		address, err := addrcheck.ParseActiveP2PKHAddress(request.Address)
		if err != nil {
			return nil, "", nil, fmt.Errorf("invalid destination address: %w", err)
		}
		locking, err := p2pkh.Lock(address)
		return []byte(*locking), request.Address, nil, err
	}
	operator, err := ec.PublicKeyFromString(request.PublicKey)
	if err != nil {
		return nil, "", nil, errors.New("invalid destination public key")
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, "", nil, err
	}
	keyID := base64.RawURLEncoding.EncodeToString(nonce[:]) + " withdrawal"
	forSelf := false
	derived, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{EncryptionArgs: sdk.EncryptionArgs{
		ProtocolID: withdrawalDestinationProtocol, KeyID: keyID,
		Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: operator},
	}, ForSelf: &forSelf}, withdrawOriginator)
	if err != nil || derived == nil || derived.PublicKey == nil {
		return nil, "", nil, errors.New("the wallet could not derive the withdrawal destination")
	}
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, withdrawOriginator)
	if err != nil || identity == nil || identity.PublicKey == nil {
		return nil, "", nil, errors.New("the wallet identity key is unavailable")
	}
	address, err := script.NewAddressFromPublicKey(derived.PublicKey, chainnet.Active().MainnetAddresses())
	if err != nil {
		return nil, "", nil, err
	}
	locking, err := p2pkh.Lock(address)
	return []byte(*locking), address.AddressString, &WithdrawalDestinationDerivation{
		Protocol: withdrawalDestinationProtocol, KeyID: keyID, SenderIdentityKey: identity.PublicKey.ToDERHex(),
	}, err
}
