package release

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const testPrivateKeyHex = "0000000000000000000000000000000000000000000000000000000000000001"

func testKey(t *testing.T) *ec.PrivateKey {
	t.Helper()
	key, err := ec.PrivateKeyFromHex(testPrivateKeyHex)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testSignature(t *testing.T) (*ec.PrivateKey, []byte, []byte) {
	t.Helper()
	key := testKey(t)
	checksums := []byte("0123456789abcdef  anvil-linux-amd64\n")
	sig, err := Sign("v3.7.1", checksums, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, checksums, sig
}

func TestRoundTripWithInjectedTrustedKey(t *testing.T) {
	key, checksums, sig := testSignature(t)
	old := trustedPublicKeyHex
	trustedPublicKeyHex = []string{hex.EncodeToString(key.PubKey().Compressed())}
	t.Cleanup(func() { trustedPublicKeyHex = old })

	signer, err := Verify("v3.7.1", checksums, sig)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !bytes.Equal(signer.Compressed(), key.PubKey().Compressed()) {
		t.Fatal("Verify returned the wrong signer")
	}
}

func TestWrongTagIsBadSignature(t *testing.T) {
	key, checksums, sig := testSignature(t)
	_, err := VerifyWithKeys("v3.7.2", checksums, sig, []*ec.PublicKey{key.PubKey()})
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v, want ErrBadSignature", err)
	}
}

func TestChangedChecksumByteIsBadSignature(t *testing.T) {
	key, checksums, sig := testSignature(t)
	checksums[0] ^= 1
	_, err := VerifyWithKeys("v3.7.1", checksums, sig, []*ec.PublicKey{key.PubKey()})
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v, want ErrBadSignature", err)
	}
}

func TestChangedSignatureByteIsBadSignature(t *testing.T) {
	key, checksums, sig := testSignature(t)
	sig[38] ^= 1 // key ID remains structurally valid but derives another signing key.
	_, err := VerifyWithKeys("v3.7.1", checksums, sig, []*ec.PublicKey{key.PubKey()})
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v, want ErrBadSignature", err)
	}
}

func TestUnknownSigner(t *testing.T) {
	_, checksums, sig := testSignature(t)
	other, _ := ec.PrivateKeyFromBytes([]byte{2})
	signer, err := VerifyWithKeys("v3.7.1", checksums, sig, []*ec.PublicKey{other.PubKey()})
	if !errors.Is(err, ErrUnknownSigner) || signer == nil {
		t.Fatalf("signer=%v err=%v, want parsed signer and ErrUnknownSigner", signer, err)
	}
}

func TestSpecificRecipientSignatureIsMalformed(t *testing.T) {
	key, checksums, sig := testSignature(t)
	sig[37] = 2
	_, err := VerifyWithKeys("v3.7.1", checksums, sig, []*ec.PublicKey{key.PubKey()})
	if !errors.Is(err, ErrMalformedSignature) {
		t.Fatalf("got %v, want ErrMalformedSignature", err)
	}
}

func TestEveryTruncatedSignatureIsRejectedWithoutPanic(t *testing.T) {
	key, checksums, sig := testSignature(t)
	for length := 0; length < len(sig); length++ {
		_, err := VerifyWithKeys("v3.7.1", checksums, sig[:length], []*ec.PublicKey{key.PubKey()})
		if err == nil {
			t.Fatalf("length %d unexpectedly verified", length)
		}
	}
}

func TestEmptyTrustedList(t *testing.T) {
	_, checksums, sig := testSignature(t)
	_, err := VerifyWithKeys("v3.7.1", checksums, sig, nil)
	if !errors.Is(err, ErrNoTrustedKeys) {
		t.Fatalf("got %v, want ErrNoTrustedKeys", err)
	}
}

func TestGarbageHex(t *testing.T) {
	_, err := ParseSigFile([]byte("not-hex\n"))
	if !errors.Is(err, ErrMalformedSignature) {
		t.Fatalf("got %v, want ErrMalformedSignature", err)
	}
}

func TestSignatureFileRoundTrip(t *testing.T) {
	sig := []byte{0, 1, 0xab, 0xff}
	formatted := FormatSigFile(sig)
	if string(formatted) != "0001abff\n" {
		t.Fatalf("FormatSigFile = %q", formatted)
	}
	parsed, err := ParseSigFile(append([]byte(" \n"), append(formatted, '\t')...))
	if err != nil || !bytes.Equal(parsed, sig) {
		t.Fatalf("ParseSigFile = %x, %v", parsed, err)
	}
}

func TestFixedBRC77Vector(t *testing.T) {
	const signatureHex = "424233010279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f8179800ff09240c9673997550cfb81c3b8ea94237cce8419c3a22ad84eee6b96baeb6333045022100eca204f64f1dc8bcc7b842deda8f7dc7558bf287d0fec29ff2f7270719e5573402207f2ae21e64fe856f41d9ae84b714b4b140a1de1a1eb21684407cbff782614a89"
	sig, err := hex.DecodeString(signatureHex)
	if err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	checksums := []byte("0123456789abcdef  anvil-linux-amd64\n")
	if _, err := VerifyWithKeys("v3.7.1", checksums, sig, []*ec.PublicKey{key.PubKey()}); err != nil {
		t.Fatalf("fixed BRC-77 vector no longer verifies: %v", err)
	}
}
