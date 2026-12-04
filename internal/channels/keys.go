package channels

import (
	"context"
	"encoding/hex"
	"fmt"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type KeyWallet interface {
	GetPublicKey(context.Context, wallet.GetPublicKeyArgs, string) (*wallet.GetPublicKeyResult, error)
	CreateSignature(context.Context, wallet.CreateSignatureArgs, string) (*wallet.CreateSignatureResult, error)
}

func keyArgs(channelID string, payer *ec.PublicKey, forSelf bool) wallet.EncryptionArgs {
	return wallet.EncryptionArgs{
		ProtocolID:   wallet.Protocol{SecurityLevel: 2, Protocol: ProtocolName},
		KeyID:        channelID,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: payer},
	}
}

func DeriveKeys(ctx context.Context, w KeyWallet, channelID, payerIdentityHex string) (payerKey, nodeKey *ec.PublicKey, err error) {
	payerIdentity, err := ec.PublicKeyFromString(payerIdentityHex)
	if err != nil {
		return nil, nil, fmt.Errorf("payer identity key: %w", err)
	}
	forSelf, notForSelf := true, false
	base := keyArgs(channelID, payerIdentity, true)
	node, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: base, ForSelf: &forSelf}, Originator)
	if err != nil || node == nil || node.PublicKey == nil {
		return nil, nil, fmt.Errorf("derive node channel key: %w", err)
	}
	payer, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: base, ForSelf: &notForSelf}, Originator)
	if err != nil || payer == nil || payer.PublicKey == nil {
		return nil, nil, fmt.Errorf("derive payer channel key: %w", err)
	}
	return payer.PublicKey, node.PublicKey, nil
}

func parsePublicKey(raw string) (*ec.PublicKey, error) {
	if len(raw) != 66 || raw != lowerHex(raw) {
		return nil, fmt.Errorf("public key must be 66 lowercase hex characters")
	}
	key, err := ec.PublicKeyFromString(raw)
	if err != nil || !compressedKey(key.Compressed()) {
		return nil, fmt.Errorf("invalid compressed public key")
	}
	return key, nil
}

func lowerHex(s string) string {
	raw, err := hex.DecodeString(s)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(raw)
}
