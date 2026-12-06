package capbox

// Toll pool items are BRC-29 key IDs. The node derives the P2PKH locking
// script for the queue owner's identity key from public data only (the SDK
// "anyone" key is the sender), so it never holds a key the owner's wallet
// does not already hold, and the owner can spend the output from the receipt
// delivered with the message.

import (
	"bytes"
	"encoding/base64"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
)

const (
	// MaxTollKeyIDBytes bounds an item: two base64 strings of at most 64
	// bytes each (88 characters) and one space is 177 bytes.
	MaxTollKeyIDBytes = 200
	maxKeyIDPartBytes = 64
)

// tollKeyID splits an item into its two base64 parts when it is
// "<derivationPrefix> <derivationSuffix>": one space, each part canonical
// standard base64 decoding to 1 through 64 bytes.
func tollKeyID(item []byte) (brc29.KeyID, bool) {
	if len(item) == 0 || len(item) > MaxTollKeyIDBytes {
		return brc29.KeyID{}, false
	}
	parts := strings.Split(string(item), " ")
	if len(parts) != 2 || !canonicalKeyIDPart(parts[0]) || !canonicalKeyIDPart(parts[1]) {
		return brc29.KeyID{}, false
	}
	return brc29.KeyID{DerivationPrefix: parts[0], DerivationSuffix: parts[1]}, true
}

func canonicalKeyIDPart(part string) bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(part)
	// The decoder skips CR and LF, so a part must also re-encode to exactly
	// itself: the receipt carries the spelling, and the owner's wallet must
	// derive the same script from it.
	return err == nil && len(raw) >= 1 && len(raw) <= maxKeyIDPartBytes &&
		base64.StdEncoding.EncodeToString(raw) == part
}

func validTollKeyID(item []byte) bool {
	_, ok := tollKeyID(item)
	return ok
}

// anyoneIdentityKey is the SDK "anyone" public key, hex. It is the sender
// identity the owner's wallet needs to internalize a toll output.
func anyoneIdentityKey() string {
	_, pub := sdk.AnyoneKey()
	return pub.ToDERHex()
}

// deriveTollScript is the P2PKH locking script of the BRC-29 key ID for the
// owner's identity key, with the anyone key as sender.
func deriveTollScript(owner string, item []byte) ([]byte, error) {
	keyID, ok := tollKeyID(item)
	if !ok {
		return nil, ErrTollScriptInvalid
	}
	ownerKey, err := ec.PublicKeyFromString(owner)
	if err != nil {
		return nil, ErrTollScriptInvalid
	}
	anyone, _ := sdk.AnyoneKey()
	locking, err := brc29.LockForCounterparty(anyone, keyID, ownerKey)
	if err != nil || locking == nil {
		return nil, ErrTollScriptInvalid
	}
	return []byte(*locking), nil
}

// derivedTollScript derives the script and applies the node-payee check.
func (s *Store) derivedTollScript(owner string, item []byte) ([]byte, error) {
	script, err := deriveTollScript(owner, item)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(script, s.opts.TollForbiddenScript) {
		return nil, ErrTollScriptInvalid
	}
	return script, nil
}

// TollReceipt is what the queue owner needs to internalize a toll output:
// the transaction and output that paid it and the BRC-29 derivation data.
// The node sets it, only on a toll delivery.
type TollReceipt struct {
	TxID              string `json:"txid"`
	Vout              int    `json:"vout"`
	Satoshis          uint64 `json:"satoshis"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}
