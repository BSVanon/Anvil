package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	// EarningsBasket holds received payments. Node-created actions never select it.
	EarningsBasket = "earnings"
	// BondBasket holds visible proof-of-funds outputs. Node-created actions never select it.
	BondBasket = "bond"
)

// EarningsDerivation is the non-secret information needed to ask the wallet
// signer for the child key that protects an earnings output.
type EarningsDerivation struct {
	Protocol     sdk.Protocol `json:"protocol"`
	KeyID        string       `json:"keyID"`
	Counterparty string       `json:"counterparty"`
}

type earningsInternalizer interface {
	EarningsEncryptor
	InternalizeAction(context.Context, sdk.InternalizeActionArgs, string) (*sdk.InternalizeActionResult, error)
}

// EarningsEncryptor is the wallet capability that seals earnings signing
// instructions.
type EarningsEncryptor interface {
	Encrypt(context.Context, sdk.EncryptArgs, string) (*sdk.EncryptResult, error)
}

// EarningsDecryptor is the wallet capability used to recover encrypted
// earnings signing instructions.
type EarningsDecryptor interface {
	Decrypt(context.Context, sdk.DecryptArgs, string) (*sdk.DecryptResult, error)
}

type encryptedEarningsDerivation struct {
	KeyID      string `json:"keyID"`
	Ciphertext string `json:"ciphertext"`
}

var earningsInstructionsProtocol = sdk.Protocol{
	SecurityLevel: sdk.SecurityLevelEveryAppAndCounterparty,
	Protocol:      "earnings instructions",
}

// InternalizeEarnings inserts one received output into the isolated earnings
// basket. It is exported so later payment transports can share the same rule.
func InternalizeEarnings(
	ctx context.Context,
	w earningsInternalizer,
	beef []byte,
	outputIndex uint32,
	derivation EarningsDerivation,
	description string,
	labels []string,
	originator string,
) error {
	custom, err := SealEarningsDerivation(ctx, w, derivation, originator)
	if err != nil {
		return err
	}
	return internalizeBasketOutput(ctx, w, beef, outputIndex, EarningsBasket, custom, description, labels, originator)
}

// SealEarningsDerivation encrypts a signing tuple to the wallet itself under a
// fresh key ID, in the form DecryptEarningsDerivation opens. Nothing in the
// result names the counterparty in the clear.
func SealEarningsDerivation(ctx context.Context, w EarningsEncryptor, derivation EarningsDerivation, originator string) (string, error) {
	plain, err := json.Marshal(derivation)
	if err != nil {
		return "", err
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	keyID := base64.RawURLEncoding.EncodeToString(nonce[:])
	encrypted, err := w.Encrypt(ctx, sdk.EncryptArgs{
		EncryptionArgs: earningsInstructionsEncryption(keyID), Plaintext: sdk.BytesList(plain),
	}, originator)
	if err != nil || encrypted == nil || len(encrypted.Ciphertext) == 0 {
		return "", errors.New("the wallet could not encrypt earnings signing instructions")
	}
	custom, err := json.Marshal(encryptedEarningsDerivation{
		KeyID: keyID, Ciphertext: base64.RawStdEncoding.EncodeToString(encrypted.Ciphertext),
	})
	if err != nil {
		return "", err
	}
	return string(custom), nil
}

// DecryptEarningsDerivation recovers the signing tuple stored by
// InternalizeEarnings. Plain records remain readable for upgrade compatibility.
func DecryptEarningsDerivation(ctx context.Context, w EarningsDecryptor, custom, originator string) (EarningsDerivation, error) {
	var envelope encryptedEarningsDerivation
	if err := json.Unmarshal([]byte(custom), &envelope); err == nil && envelope.KeyID != "" && envelope.Ciphertext != "" {
		ciphertext, err := base64.RawStdEncoding.DecodeString(envelope.Ciphertext)
		if err != nil {
			return EarningsDerivation{}, err
		}
		decrypted, err := w.Decrypt(ctx, sdk.DecryptArgs{
			EncryptionArgs: earningsInstructionsEncryption(envelope.KeyID), Ciphertext: sdk.BytesList(ciphertext),
		}, originator)
		if err != nil || decrypted == nil || len(decrypted.Plaintext) == 0 {
			return EarningsDerivation{}, errors.New("the wallet could not decrypt earnings signing instructions")
		}
		var derivation EarningsDerivation
		if err := json.Unmarshal(decrypted.Plaintext, &derivation); err != nil {
			return EarningsDerivation{}, err
		}
		return derivation, nil
	}
	// Compatibility with earnings outputs inserted before instructions were encrypted.
	var derivation EarningsDerivation
	if err := json.Unmarshal([]byte(custom), &derivation); err != nil {
		return EarningsDerivation{}, err
	}
	return derivation, nil
}

func earningsInstructionsEncryption(keyID string) sdk.EncryptionArgs {
	return sdk.EncryptionArgs{
		ProtocolID: earningsInstructionsProtocol, KeyID: keyID,
		Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeSelf},
	}
}

func internalizeBasketOutput(
	ctx context.Context,
	w earningsInternalizer,
	beef []byte,
	outputIndex uint32,
	basket string,
	custom string,
	description string,
	labels []string,
	originator string,
) error {
	// A handle that carries the pots lock (the API's wallet) inserts under it;
	// the scanner and Withdraw hold the lock themselves and pass the bare wallet.
	if locker, ok := w.(potLocker); ok {
		locker.LockPots()
		defer locker.UnlockPots()
	}
	result, err := w.InternalizeAction(ctx, sdk.InternalizeActionArgs{
		Tx:          beef,
		Description: description,
		Labels:      labels,
		Outputs: []sdk.InternalizeOutput{{
			OutputIndex: outputIndex,
			Protocol:    sdk.InternalizeProtocolBasketInsertion,
			InsertionRemittance: &sdk.BasketInsertion{
				Basket:             basket,
				CustomInstructions: custom,
			},
		}},
	}, originator)
	if err != nil {
		return err
	}
	if result == nil || !result.Accepted {
		return ErrBasketOutputRefused
	}
	return nil
}

// ErrBasketOutputRefused is the wallet's own answer that it will not take the
// output: a conclusive refusal of the payment, unlike a storage or deadline
// error, after which the same insertion can succeed.
var ErrBasketOutputRefused = errors.New("the wallet did not accept the basket output")

// InternalizeSealedEarnings records output outputIndex of beef in the earnings
// basket with signing instructions SealEarningsDerivation already sealed, so a
// caller that kept the sealed form can insert the output later unchanged.
func InternalizeSealedEarnings(
	ctx context.Context,
	w earningsInternalizer,
	beef []byte,
	outputIndex uint32,
	sealed string,
	description string,
	labels []string,
	originator string,
) error {
	if sealed == "" {
		return errors.New("earnings signing instructions are missing")
	}
	return internalizeBasketOutput(ctx, w, beef, outputIndex, EarningsBasket, sealed, description, labels, originator)
}
