// Package release signs and verifies Anvil release checksum manifests.
package release

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/message"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

var (
	ErrNoTrustedKeys      = errors.New("no trusted release keys")
	ErrMalformedSignature = errors.New("malformed release signature")
	ErrUnknownSigner      = errors.New("unknown release signer")
	ErrBadSignature       = errors.New("bad release signature")
)

var brc77Version = []byte{0x42, 0x42, 0x33, 0x01}

const brc77HeaderLen = 4 + 33 + 1 + 32

// Message returns the exact bytes covered by a release signature.
func Message(tag string, checksums []byte) []byte {
	prefix := []byte("anvil release " + tag + "\n")
	return append(prefix, checksums...)
}

// Sign creates an anyone-verifiable BRC-77 signature for a release manifest.
func Sign(tag string, checksums []byte, key *ec.PrivateKey) ([]byte, error) {
	if err := ValidTag(tag); err != nil {
		return nil, err
	}
	if key == nil {
		return nil, errors.New("release signing key is nil")
	}
	return message.Sign(Message(tag, checksums), key, nil)
}

// Verify checks a signature against the public keys compiled into Anvil.
func Verify(tag string, checksums, sig []byte) (*ec.PublicKey, error) {
	if err := ValidTag(tag); err != nil {
		return nil, err
	}
	keys, err := TrustedKeys()
	if err != nil {
		return nil, err
	}
	return VerifyWithKeys(tag, checksums, sig, keys)
}

// VerifyWithKeys checks a signature against an explicit set of trusted keys.
// It is useful to independent verifiers and keeps upgrade verification easy to
// reuse without changing the binary's built-in trust roots.
func VerifyWithKeys(tag string, checksums, sig []byte, keys []*ec.PublicKey) (signer *ec.PublicKey, err error) {
	if err := ValidTag(tag); err != nil {
		return nil, err
	}
	signer, err = parseSignature(sig)
	if err != nil {
		return signer, err
	}
	if len(keys) == 0 {
		return signer, ErrNoTrustedKeys
	}

	known := false
	for _, key := range keys {
		if key != nil && bytes.Equal(key.Compressed(), signer.Compressed()) {
			known = true
			break
		}
	}
	if !known {
		return signer, ErrUnknownSigner
	}

	valid, verifyErr := safeMessageVerify(Message(tag, checksums), sig)
	if verifyErr != nil {
		return signer, verifyErr
	}
	if !valid {
		return signer, ErrBadSignature
	}
	return signer, nil
}

// TrustedKeys returns the public keys compiled into this binary.
func TrustedKeys() ([]*ec.PublicKey, error) {
	keys := make([]*ec.PublicKey, 0, len(trustedPublicKeyHex))
	for _, encoded := range trustedPublicKeyHex {
		raw, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("compiled release key is invalid: %w", err)
		}
		key, err := ec.ParsePubKey(raw)
		if err != nil || len(raw) != 33 {
			return nil, errors.New("compiled release key is not a compressed public key")
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// ParsePublicKey parses one compressed public key in hexadecimal form.
func ParsePublicKey(encoded string) (*ec.PublicKey, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(raw) != 33 {
		return nil, errors.New("public key must be a 33-byte compressed key in hex")
	}
	key, err := ec.ParsePubKey(raw)
	if err != nil {
		return nil, errors.New("public key must be a valid compressed key")
	}
	return key, nil
}

// ParseSigFile decodes a whitespace-trimmed, lowercase-or-uppercase hex file.
func ParseSigFile(contents []byte) ([]byte, error) {
	encoded := strings.TrimSpace(string(contents))
	if encoded == "" {
		return nil, fmt.Errorf("%w: empty file", ErrMalformedSignature)
	}
	sig, err := hex.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid hex", ErrMalformedSignature)
	}
	return sig, nil
}

// FormatSigFile encodes a signature as one lowercase-hex line.
func FormatSigFile(sig []byte) []byte {
	return []byte(hex.EncodeToString(sig) + "\n")
}

func parseSignature(sig []byte) (*ec.PublicKey, error) {
	if len(sig) < brc77HeaderLen+8 {
		return nil, fmt.Errorf("%w: too short", ErrMalformedSignature)
	}
	if !bytes.Equal(sig[:4], brc77Version) {
		return nil, fmt.Errorf("%w: unsupported BRC-77 version", ErrMalformedSignature)
	}
	signer, err := ec.ParsePubKey(sig[4:37])
	if err != nil {
		return nil, fmt.Errorf("%w: invalid signer public key", ErrMalformedSignature)
	}
	if sig[37] != 0 {
		return signer, fmt.Errorf("%w: signature is not anyone-verifiable", ErrMalformedSignature)
	}
	if !validDERLayout(sig[brc77HeaderLen:]) {
		return signer, fmt.Errorf("%w: invalid DER signature", ErrMalformedSignature)
	}
	return signer, nil
}

func validDERLayout(der []byte) bool {
	if len(der) < 8 || der[0] != 0x30 || int(der[1]) != len(der)-2 || der[2] != 0x02 {
		return false
	}
	rLen := int(der[3])
	sMarker := 4 + rLen
	if rLen == 0 || sMarker+2 > len(der) || der[sMarker] != 0x02 {
		return false
	}
	sLen := int(der[sMarker+1])
	return sLen > 0 && sMarker+2+sLen == len(der)
}

func safeMessageVerify(msg, sig []byte) (valid bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			valid = false
			err = fmt.Errorf("%w: BRC-77 verifier rejected its layout", ErrMalformedSignature)
		}
	}()
	valid, err = message.Verify(msg, sig, nil)
	if err != nil {
		return false, fmt.Errorf("%w: BRC-77 verification failed", ErrBadSignature)
	}
	return valid, nil
}
