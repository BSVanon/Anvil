// Package addrcheck validates P2PKH address checksums before SDK parsing.
package addrcheck

import (
	"bytes"
	"errors"

	"github.com/BSVanon/Anvil/internal/chainnet"
	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
	primitives "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
)

var ErrChecksum = errors.New("address checksum does not match")
var ErrNotMainnet = errors.New("address is not a mainnet P2PKH address")
var ErrNotTestnet = errors.New("address is not a testnet P2PKH address")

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
	return ParseNetworkP2PKHAddress(value, chainnet.Mainnet)
}

// ParseNetworkP2PKHAddress applies the canonical checksum parser and then
// requires network n's P2PKH version byte, returning ErrNotMainnet or
// ErrNotTestnet for an address of the other network.
func ParseNetworkP2PKHAddress(value string, n chainnet.Network) (*script.Address, error) {
	address, err := ParseP2PKHAddressFor(value, chainnet.For(n).AddressVersion)
	if errors.Is(err, errWrongVersion) {
		if n == chainnet.Testnet {
			return nil, ErrNotTestnet
		}
		return nil, ErrNotMainnet
	}
	return address, err
}

// ParseActiveP2PKHAddress is ParseNetworkP2PKHAddress for the network this
// process runs on (chainnet.Active).
func ParseActiveP2PKHAddress(value string) (*script.Address, error) {
	return ParseNetworkP2PKHAddress(value, chainnet.Active().Network)
}

var errWrongVersion = errors.New("address version byte does not match")

// ParseP2PKHAddressFor applies the canonical checksum parser and then
// requires the given P2PKH version byte.
func ParseP2PKHAddressFor(value string, version byte) (*script.Address, error) {
	address, err := ParseP2PKHAddress(value)
	if err != nil {
		return nil, err
	}
	decoded, err := base58.Decode(value)
	if err != nil || len(decoded) != 25 {
		return nil, ErrChecksum
	}
	if decoded[0] != version {
		return nil, errWrongVersion
	}
	return address, nil
}
