// Package addrcheck validates P2PKH address checksums before SDK parsing.
package addrcheck

import (
	"bytes"
	"errors"

	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
	primitives "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
)

var ErrChecksum = errors.New("address checksum does not match")
var ErrNotMainnet = errors.New("address is not a mainnet P2PKH address")

// ParseP2PKHAddress parses a mainnet or testnet P2PKH address with Base58Check.
func ParseP2PKHAddress(value string) (*script.Address, error) {
	address, err := script.NewAddressFromString(value)
	if err != nil {
		return nil, err
	}
	decoded, err := base58.Decode(value)
	if err != nil {
		return nil, ErrChecksum
	}
	if len(decoded) != 25 {
		return nil, ErrChecksum
	}
	checksum := primitives.Sha256d(decoded[:21])
	if !bytes.Equal(decoded[21:], checksum[:4]) {
		return nil, ErrChecksum
	}
	return address, nil
}

// ParseMainnetP2PKHAddress applies the canonical checksum parser and then
// requires the mainnet P2PKH version byte.
func ParseMainnetP2PKHAddress(value string) (*script.Address, error) {
	address, err := ParseP2PKHAddress(value)
	if err != nil {
		return nil, err
	}
	decoded, err := base58.Decode(value)
	if err != nil || len(decoded) != 25 {
		return nil, ErrChecksum
	}
	if decoded[0] != 0x00 {
		return nil, ErrNotMainnet
	}
	return address, nil
}
