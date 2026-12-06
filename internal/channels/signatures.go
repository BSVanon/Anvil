package channels

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/big"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

var halfCurveOrder = new(big.Int).Rsh(new(big.Int).Set(ec.S256().N), 1)

func validateTransactionSignature(raw []byte) error {
	if len(raw) < 9 || raw[len(raw)-1] != byte(SignatureHash) {
		return fmt.Errorf("signature must end in 0x41")
	}
	return validateDER(raw[:len(raw)-1])
}

// validateDER checks a bare ECDSA signature: strict DER and low S.
func validateDER(der []byte) error {
	if len(der) < 8 {
		return fmt.Errorf("signature is not strict DER")
	}
	sig, err := ec.FromDER(der)
	if err != nil || sig == nil || sig.R == nil || sig.S == nil {
		return fmt.Errorf("signature is not strict DER")
	}
	canonical, err := sig.ToDER()
	if err != nil || !bytes.Equal(canonical, der) {
		return fmt.Errorf("signature is not strict DER")
	}
	if sig.S.Sign() <= 0 || sig.S.Cmp(halfCurveOrder) > 0 {
		return fmt.Errorf("signature is not low-S")
	}
	return nil
}

func verifyTransactionSignature(raw, digest []byte, key *ec.PublicKey) error {
	if err := validateTransactionSignature(raw); err != nil {
		return err
	}
	sig, err := ec.FromDER(raw[:len(raw)-1])
	if err != nil || !sig.Verify(digest, key) {
		return fmt.Errorf("signature does not verify")
	}
	return nil
}

// verifyDetachedSignature checks a §7.2 message signature: strict DER, low S,
// no sighash byte, over digest, against key.
func verifyDetachedSignature(der, digest []byte, key *ec.PublicKey) error {
	if err := validateDER(der); err != nil {
		return err
	}
	sig, err := ec.FromDER(der)
	if err != nil || !sig.Verify(digest, key) {
		return fmt.Errorf("signature does not verify")
	}
	return nil
}

func validateTransactionSignatureHex(value string) error {
	if value == "" || value != lowerHex(value) {
		return fmt.Errorf("signature must be lowercase hex")
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return err
	}
	return validateTransactionSignature(raw)
}
