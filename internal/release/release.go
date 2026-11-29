// Package release signs and verifies Anvil release checksum manifests.
package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

var (
	ErrNoTrustedKeys      = errors.New("no trusted release keys")
	ErrMalformedSignature = errors.New("malformed release signature")
	ErrUnknownSigner      = errors.New("unknown release signer")
	ErrBadSignature       = errors.New("bad release signature")
)

var signatureMagic = []byte{'A', 'N', 'V', 1}

// Message returns the exact bytes covered by a release signature.
func Message(tag string, checksums []byte) []byte {
	prefix := []byte("anvil release " + tag + "\n")
	return append(prefix, checksums...)
}

// Sign creates a version-one release signature using key directly.
func Sign(tag string, checksums []byte, key *ec.PrivateKey) ([]byte, error) {
	if err := ValidTag(tag); err != nil {
		return nil, err
	}
	if key == nil {
		return nil, errors.New("release signing key is nil")
	}
	digest := sha256.Sum256(Message(tag, checksums))
	sig, err := key.Sign(digest[:])
	if err != nil {
		return nil, err
	}
	return Encode(key.PubKey(), sig)
}

// Encode packages a wallet-produced public key and ECDSA signature.
func Encode(pub *ec.PublicKey, sig *ec.Signature) ([]byte, error) {
	if pub == nil || len(pub.Compressed()) != 33 {
		return nil, errors.New("release signer public key is invalid")
	}
	if sig == nil || sig.R == nil || sig.S == nil || sig.R.Sign() <= 0 || sig.S.Sign() <= 0 ||
		sig.R.Cmp(ec.S256().N) >= 0 || sig.S.Cmp(ec.S256().N) >= 0 || isHighS(sig.S) {
		return nil, errors.New("release signature is invalid or high-S")
	}
	der := sig.Serialize()
	if !strictDER(der) {
		return nil, errors.New("release signature is not strict DER")
	}
	encoded := make([]byte, 0, len(signatureMagic)+33+len(der))
	encoded = append(encoded, signatureMagic...)
	encoded = append(encoded, pub.Compressed()...)
	return append(encoded, der...), nil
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
func VerifyWithKeys(tag string, checksums, encoded []byte, keys []*ec.PublicKey) (signer *ec.PublicKey, err error) {
	defer func() {
		if recover() != nil {
			signer, err = nil, ErrMalformedSignature
		}
	}()
	if err := ValidTag(tag); err != nil {
		return nil, err
	}
	signer, sig, err := parseSignature(encoded)
	if err != nil {
		return signer, err
	}
	if len(keys) == 0 {
		return signer, ErrNoTrustedKeys
	}
	for _, key := range keys {
		if key != nil && bytes.Equal(key.Compressed(), signer.Compressed()) {
			digest := sha256.Sum256(Message(tag, checksums))
			if !sig.Verify(digest[:], signer) {
				return signer, ErrBadSignature
			}
			return signer, nil
		}
	}
	return signer, ErrUnknownSigner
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
func FormatSigFile(sig []byte) []byte { return []byte(hex.EncodeToString(sig) + "\n") }

func parseSignature(encoded []byte) (*ec.PublicKey, *ec.Signature, error) {
	if len(encoded) < len(signatureMagic)+33+8 || !bytes.Equal(encoded[:4], signatureMagic) {
		return nil, nil, ErrMalformedSignature
	}
	pubBytes := encoded[4:37]
	pub, err := ec.ParsePubKey(pubBytes)
	if err != nil || len(pubBytes) != 33 || !bytes.Equal(pub.Compressed(), pubBytes) {
		return nil, nil, ErrMalformedSignature
	}
	der := encoded[37:]
	if !strictDER(der) {
		return pub, nil, ErrMalformedSignature
	}
	sig, err := ec.FromDER(der)
	if err != nil || sig.R == nil || sig.S == nil || sig.R.Sign() <= 0 || sig.S.Sign() <= 0 ||
		sig.R.Cmp(ec.S256().N) >= 0 || sig.S.Cmp(ec.S256().N) >= 0 || isHighS(sig.S) {
		return pub, nil, ErrMalformedSignature
	}
	return pub, sig, nil
}

func strictDER(der []byte) bool {
	if len(der) < 8 || der[0] != 0x30 || int(der[1]) != len(der)-2 || der[2] != 0x02 {
		return false
	}
	rLen := int(der[3])
	sAt := 4 + rLen
	if rLen == 0 || sAt+2 > len(der) || der[sAt] != 0x02 {
		return false
	}
	sLen := int(der[sAt+1])
	if sLen == 0 || sAt+2+sLen != len(der) {
		return false
	}
	return strictPositiveInteger(der[4:sAt]) && strictPositiveInteger(der[sAt+2:])
}

func strictPositiveInteger(value []byte) bool {
	return len(value) > 0 && !(len(value) == 1 && value[0] == 0) && value[0]&0x80 == 0 &&
		!(len(value) > 1 && value[0] == 0 && value[1]&0x80 == 0)
}

func isHighS(s *big.Int) bool {
	half := new(big.Int).Rsh(new(big.Int).Set(ec.S256().N), 1)
	return s.Cmp(half) > 0
}
