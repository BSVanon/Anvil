package channels

import (
	"bytes"
	"fmt"

	hash "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
)

func ChannelScript(payerKey, nodeKey []byte) (*script.Script, error) {
	if !compressedKey(payerKey) || !compressedKey(nodeKey) {
		return nil, fmt.Errorf("channel keys must be compressed secp256k1 keys")
	}
	b := make([]byte, 0, 71)
	b = append(b, 0x52, 0x21)
	b = append(b, payerKey...)
	b = append(b, 0x21)
	b = append(b, nodeKey...)
	b = append(b, 0x52, 0xae)
	return script.NewFromBytes(b), nil
}

func P2PKHScript(pubKey []byte) (*script.Script, error) {
	if !compressedKey(pubKey) {
		return nil, fmt.Errorf("P2PKH key must be compressed")
	}
	b := []byte{0x76, 0xa9, 0x14}
	b = append(b, hash.Hash160(pubKey)...)
	b = append(b, 0x88, 0xac)
	return script.NewFromBytes(b), nil
}

func ChannelUnlockingScript(payerSig, nodeSig []byte) (*script.Script, error) {
	if err := validateTransactionSignature(payerSig); err != nil {
		return nil, fmt.Errorf("payer signature: %w", err)
	}
	if err := validateTransactionSignature(nodeSig); err != nil {
		return nil, fmt.Errorf("node signature: %w", err)
	}
	s := script.NewFromBytes([]byte{0x00})
	if err := s.AppendPushData(payerSig); err != nil {
		return nil, err
	}
	if err := s.AppendPushData(nodeSig); err != nil {
		return nil, err
	}
	return s, nil
}

func compressedKey(key []byte) bool {
	return len(key) == 33 && (key[0] == 0x02 || key[0] == 0x03) && !bytes.Equal(key[1:], make([]byte, 32))
}
