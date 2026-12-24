package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	uhrpAdvertProtocolName = "uhrp advertisement"
	uhrpAdvertKeyID        = "1"
	uhrpTopicName          = "tm_uhrp"
	UHRPAdvertBasket       = "uhrp advertisements"
)

var uhrpAdvertProtocol = wallet.Protocol{
	SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty,
	Protocol:      uhrpAdvertProtocolName,
}

// SubmitAdvert admits and publishes a node-created transaction through the
// node's own overlay engine.
type SubmitAdvert func(context.Context, overlay.TaggedBEEF) error

// Advertiser mints and renews canonical BRC-26 UHRP PushDrop outputs.
type Advertiser struct {
	wallet    wallet.Interface
	publicURL string
	submit    SubmitAdvert
}

func NewAdvertiser(w wallet.Interface, publicURL string, submit SubmitAdvert) *Advertiser {
	return &Advertiser{wallet: w, publicURL: strings.TrimRight(publicURL, "/"), submit: submit}
}

// Mint finalizes the first availability transaction without submitting it.
func (a *Advertiser) Mint(ctx context.Context, obj Object) (Advertisement, bool, error) {
	if err := a.readyToMint(); err != nil {
		return Advertisement{}, false, err
	}
	lock, err := a.lock(ctx, obj, obj.Expiry)
	if err != nil {
		return Advertisement{}, mintOutcomeUncertain(ctx, err), err
	}
	noRandom := false
	result, err := a.wallet.CreateAction(ctx, wallet.CreateActionArgs{
		Description: "UHRP content availability advertisement",
		Outputs: []wallet.CreateActionOutput{{
			LockingScript: lock, Satoshis: 1, Basket: UHRPAdvertBasket,
			OutputDescription: "UHRP advertisement token",
			Tags:              []string{"object_identifier_" + hex.EncodeToString([]byte(obj.ID)), "expiry_time_" + fmt.Sprint(obj.Expiry)},
		}},
		Labels:  []string{nodeaction.Label},
		Options: &wallet.CreateActionOptions{RandomizeOutputs: &noRandom},
	}, "")
	if err != nil {
		return Advertisement{}, mintOutcomeUncertain(ctx, err), fmt.Errorf("create UHRP advertisement: %w%w", err, errMintCreateAction)
	}
	if result == nil || len(result.Tx) == 0 {
		return Advertisement{}, true, errors.New("create UHRP advertisement returned no transaction")
	}
	beef, tx, txid, err := atomicWalletBEEF(result.Tx)
	if err != nil {
		return Advertisement{}, true, err
	}
	index := outputIndex(tx, lock)
	if index < 0 {
		return Advertisement{}, true, errors.New("created UHRP advertisement output is missing")
	}
	return Advertisement{Outpoint: transaction.Outpoint{Txid: *txid, Index: uint32(index)}.String(), BEEF: beef}, true, nil // #nosec G115 -- index is checked non-negative and bounded by the transaction outputs.
}

// mintOutcomeUncertain reports whether a failed mint must keep the committed
// object (keep=true). A call cut by its context, cancelled or past its
// deadline, may have reached the wallet, and its outcome is not known: the
// object stays for the advert reconciliation, which finds any output the
// wallet made. Only a definitive refusal, the wallet answering no while the
// call was still live, lets the caller delete the object.
func mintOutcomeUncertain(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// MintRenewal finalizes a transaction spending the current advert without
// submitting it.
func (a *Advertiser) MintRenewal(ctx context.Context, obj Object, newExpiry int64) (Advertisement, bool, error) {
	if err := a.readyToMint(); err != nil {
		return Advertisement{}, false, err
	}
	if obj.AdvertOutpoint == "" || len(obj.AdvertBEEF) == 0 {
		return Advertisement{}, false, errors.New("old UHRP advertisement is unavailable")
	}
	old, err := transaction.OutpointFromString(obj.AdvertOutpoint)
	if err != nil {
		return Advertisement{}, false, fmt.Errorf("parse old UHRP advertisement: %w", err)
	}
	lock, err := a.lock(ctx, obj, newExpiry)
	if err != nil {
		return Advertisement{}, false, err
	}
	pd := pushdrop.PushDrop{Wallet: a.wallet}
	unlocker := pd.Unlock(ctx, uhrpAdvertProtocol, uhrpAdvertKeyID,
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, wallet.SignOutputsAll, false)
	noRandom := false
	created, err := a.wallet.CreateAction(ctx, wallet.CreateActionArgs{
		Description: "Renew UHRP content availability advertisement",
		InputBEEF:   obj.AdvertBEEF,
		Inputs: []wallet.CreateActionInput{{
			Outpoint: *old, InputDescription: "Redeem old UHRP advertisement",
			UnlockingScriptLength: unlocker.EstimateLength(),
		}},
		Outputs: []wallet.CreateActionOutput{{
			LockingScript: lock, Satoshis: 1, Basket: UHRPAdvertBasket,
			OutputDescription: "Renewed UHRP advertisement token",
			Tags:              []string{"object_identifier_" + hex.EncodeToString([]byte(obj.ID)), "expiry_time_" + fmt.Sprint(newExpiry)},
		}},
		Labels:  []string{nodeaction.Label},
		Options: &wallet.CreateActionOptions{RandomizeOutputs: &noRandom},
	}, "")
	if err != nil {
		return Advertisement{}, false, fmt.Errorf("create UHRP renewal: %w", err)
	}
	if created == nil || created.SignableTransaction == nil || len(created.SignableTransaction.Tx) == 0 {
		return Advertisement{}, true, errors.New("create UHRP renewal returned no signable transaction")
	}
	_, partial, _, err := transaction.ParseBeef(created.SignableTransaction.Tx)
	if err != nil || partial == nil {
		return Advertisement{}, true, fmt.Errorf("parse UHRP renewal: %w", err)
	}
	input := findAdvertInput(partial, *old)
	if input < 0 {
		return Advertisement{}, true, errors.New("UHRP renewal is missing the old advertisement input")
	}
	unlockingScript, err := unlocker.Sign(partial, input)
	if err != nil {
		return Advertisement{}, true, fmt.Errorf("sign UHRP renewal input: %w", err)
	}
	signed, err := a.wallet.SignAction(ctx, wallet.SignActionArgs{
		Reference: created.SignableTransaction.Reference,
		Spends: map[uint32]wallet.SignActionSpend{
			uint32(input): {UnlockingScript: unlockingScript.Bytes()}, // #nosec G115 -- input is checked non-negative.
		},
	}, "")
	if err != nil {
		return Advertisement{}, true, fmt.Errorf("sign UHRP renewal: %w", err)
	}
	if signed == nil || len(signed.Tx) == 0 {
		return Advertisement{}, true, errors.New("sign UHRP renewal returned no transaction")
	}
	beef, tx, txid, err := atomicWalletBEEF(signed.Tx)
	if err != nil {
		return Advertisement{}, true, err
	}
	index := outputIndex(tx, lock)
	if index < 0 {
		return Advertisement{}, true, errors.New("renewed UHRP advertisement output is missing")
	}
	return Advertisement{Outpoint: transaction.Outpoint{Txid: *txid, Index: uint32(index)}.String(), BEEF: beef}, true, nil // #nosec G115 -- index is checked and bounded.
}

// Submit sends an already-finalized transaction through the local overlay.
// Re-submission is intentional: the overlay's duplicate path is idempotent.
func (a *Advertiser) Submit(ctx context.Context, advert Advertisement) error {
	if a == nil || a.submit == nil {
		return errors.New("UHRP advertiser submitter is unavailable")
	}
	if len(advert.BEEF) == 0 || advert.Outpoint == "" {
		return errors.New("UHRP advertisement is empty")
	}
	if err := a.submit(ctx, overlay.TaggedBEEF{Beef: advert.BEEF, Topics: []string{uhrpTopicName}}); err != nil {
		return fmt.Errorf("submit UHRP advertisement: %w", err)
	}
	return nil
}

// BuildRevocation spends one availability output without a successor, but
// deliberately leaves the signed action in noSend. The caller must durably
// store the returned BEEF, submit it to tm_uhrp, and only then call
// SendRevocation.
// BuildRevocation creates and signs, without sending, the transaction that
// spends advert. keep receives the wallet's action reference as soon as
// CreateAction returns, before anything else can stop the process, so a
// restart aborts the action by reference (see Store.recoverRevocationActions).
func (a *Advertiser) BuildRevocation(ctx context.Context, obj Object, advert Advertisement, keep func(reference string) error, failpoint func(string) error) (TakedownRevocation, error) {
	if a == nil || a.wallet == nil {
		return TakedownRevocation{}, errors.New("UHRP advertiser is unavailable")
	}
	old, err := transaction.OutpointFromString(advert.Outpoint)
	if err != nil {
		return TakedownRevocation{}, fmt.Errorf("parse UHRP advertisement: %w", err)
	}
	if len(advert.BEEF) == 0 {
		return TakedownRevocation{}, errors.New("UHRP advertisement BEEF is unavailable")
	}
	pd := pushdrop.PushDrop{Wallet: a.wallet}
	unlocker := pd.Unlock(ctx, uhrpAdvertProtocol, uhrpAdvertKeyID,
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, wallet.SignOutputsAll, false)
	noSend := true
	created, err := a.wallet.CreateAction(ctx, wallet.CreateActionArgs{
		Description: "Revoke UHRP content availability advertisement",
		InputBEEF:   advert.BEEF,
		Labels:      append(revocationLabels(obj), nodeaction.Label),
		Inputs: []wallet.CreateActionInput{{
			Outpoint: *old, InputDescription: "Redeem UHRP advertisement",
			UnlockingScriptLength: unlocker.EstimateLength(),
		}},
		Options: &wallet.CreateActionOptions{NoSend: &noSend},
	}, "")
	if err != nil {
		return TakedownRevocation{}, fmt.Errorf("create UHRP revocation: %w", err)
	}
	if failpoint != nil {
		if err := failpoint(TakedownBeforeReferenceKept); err != nil {
			return TakedownRevocation{}, err
		}
	}
	if created == nil || created.SignableTransaction == nil || len(created.SignableTransaction.Tx) == 0 {
		return TakedownRevocation{}, errors.New("create UHRP revocation returned no signable transaction")
	}
	if keep != nil {
		if err := keep(string(created.SignableTransaction.Reference)); err != nil {
			return TakedownRevocation{}, fmt.Errorf("keep UHRP revocation reference: %w", err)
		}
	}
	if failpoint != nil {
		if err := failpoint(TakedownAfterCreateAction); err != nil {
			return TakedownRevocation{}, err
		}
	}
	_, partial, _, err := transaction.ParseBeef(created.SignableTransaction.Tx)
	if err != nil || partial == nil {
		return TakedownRevocation{}, fmt.Errorf("parse UHRP revocation: %w", err)
	}
	input := findAdvertInput(partial, *old)
	if input < 0 {
		return TakedownRevocation{}, errors.New("UHRP revocation is missing the advertisement input")
	}
	unlockingScript, err := unlocker.Sign(partial, input)
	if err != nil {
		return TakedownRevocation{}, fmt.Errorf("sign UHRP revocation input: %w", err)
	}
	signed, err := a.wallet.SignAction(ctx, wallet.SignActionArgs{
		Reference: created.SignableTransaction.Reference,
		Spends: map[uint32]wallet.SignActionSpend{
			uint32(input): {UnlockingScript: unlockingScript.Bytes()}, // #nosec G115 -- input is checked non-negative.
		},
		Options: &wallet.SignActionOptions{NoSend: &noSend},
	}, "")
	if err != nil {
		return TakedownRevocation{}, fmt.Errorf("sign UHRP revocation: %w", err)
	}
	if failpoint != nil {
		if err := failpoint(TakedownAfterSignAction); err != nil {
			return TakedownRevocation{}, err
		}
	}
	if signed == nil || len(signed.Tx) == 0 {
		return TakedownRevocation{}, errors.New("sign UHRP revocation returned no transaction")
	}
	beef, _, _, err := atomicWalletBEEF(signed.Tx)
	if err != nil {
		return TakedownRevocation{}, err
	}
	return TakedownRevocation{Outpoint: advert.Outpoint, BEEF: beef}, nil
}

func (a *Advertiser) SubmitRevocation(ctx context.Context, beef []byte) error {
	if a == nil || a.submit == nil {
		return errors.New("UHRP advertiser submitter is unavailable")
	}
	if len(beef) == 0 {
		return errors.New("UHRP revocation is empty")
	}
	if err := a.submit(ctx, overlay.TaggedBEEF{Beef: beef, Topics: []string{uhrpTopicName}}); err != nil {
		return fmt.Errorf("submit UHRP revocation: %w", err)
	}
	return nil
}

// SendRevocation releases an already durable and locally submitted noSend
// transaction through the wallet's sendWith-only path.
func (a *Advertiser) SendRevocation(ctx context.Context, revocation TakedownRevocation) error {
	if a == nil || a.wallet == nil {
		return errors.New("UHRP advertiser is unavailable")
	}
	_, _, txid, err := atomicWalletBEEF(revocation.BEEF)
	if err != nil {
		return fmt.Errorf("parse UHRP revocation for sendWith: %w", err)
	}
	result, err := a.wallet.CreateAction(ctx, wallet.CreateActionArgs{
		Description: "Broadcast UHRP content availability revocation",
		Labels:      []string{nodeaction.Label},
		Options:     &wallet.CreateActionOptions{SendWith: []chainhash.Hash{*txid}},
	}, "")
	if err != nil {
		return fmt.Errorf("send UHRP revocation: %w", err)
	}
	if result == nil {
		return errors.New("send UHRP revocation returned no result")
	}
	for _, sent := range result.SendWithResults {
		if sent.Txid.IsEqual(txid) && sent.Status == wallet.ActionResultStatusFailed {
			return errors.New("send UHRP revocation failed")
		}
	}
	return nil
}

func revocationLabels(obj Object) []string {
	return []string{"uhrp revocation", "object_identifier_" + hex.EncodeToString([]byte(obj.ID))}
}

func (a *Advertiser) readyToMint() error {
	if a == nil || a.wallet == nil {
		return errors.New("UHRP advertiser is unavailable")
	}
	if a.publicURL == "" {
		return errors.New("UHRP public URL is unavailable")
	}
	return nil
}

func (a *Advertiser) lock(ctx context.Context, obj Object, expiry int64) ([]byte, error) {
	identity, err := a.wallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil || identity == nil || identity.PublicKey == nil {
		return nil, fmt.Errorf("get UHRP host identity: %w", err)
	}
	hash, err := hex.DecodeString(obj.Hash)
	if err != nil || len(hash) != 32 {
		return nil, errors.New("stored content hash is invalid")
	}
	fields := [][]byte{
		identity.PublicKey.Compressed(), hash, []byte(a.publicURL + "/cdn/" + obj.ID),
		util.VarInt(uint64(expiry)).Bytes(), util.VarInt(uint64(obj.Size)).Bytes(), // #nosec G115 -- stored expiry and size are validated non-negative.
	}
	pd := pushdrop.PushDrop{Wallet: a.wallet}
	lock, err := pd.Lock(ctx, fields, uhrpAdvertProtocol, uhrpAdvertKeyID,
		wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		return nil, fmt.Errorf("lock UHRP advertisement: %w", err)
	}
	return lock.Bytes(), nil
}

func atomicWalletBEEF(raw []byte) ([]byte, *transaction.Transaction, *chainhash.Hash, error) {
	beef, tx, txid, err := transaction.ParseBeef(raw)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse wallet BEEF: %w", err)
	}
	if beef == nil || tx == nil || txid == nil {
		return nil, nil, nil, errors.New("wallet returned empty BEEF")
	}
	atomic, err := beef.AtomicBytes(txid)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode wallet BEEF: %w", err)
	}
	return atomic, tx, txid, nil
}

func outputIndex(tx *transaction.Transaction, lockingScript []byte) int {
	for i, output := range tx.Outputs {
		if output.LockingScript != nil && bytes.Equal(output.LockingScript.Bytes(), lockingScript) {
			return i
		}
	}
	return -1
}

func findAdvertInput(tx *transaction.Transaction, outpoint transaction.Outpoint) int {
	for i, input := range tx.Inputs {
		if input.SourceTXID != nil && input.SourceTXID.IsEqual(&outpoint.Txid) && input.SourceTxOutIndex == outpoint.Index {
			return i
		}
	}
	return -1
}
