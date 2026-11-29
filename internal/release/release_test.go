package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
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
	sig[len(sig)-1] ^= 1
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

func TestMalformedSignatures(t *testing.T) {
	key, checksums, sig := testSignature(t)
	cases := [][]byte{
		nil,
		[]byte{0x42, 0x42, 0x33, 0x01}, // previous BRC-77 marker
		append(append([]byte{}, sig...), 0),
	}
	badKey := append([]byte{}, sig...)
	badKey[4] = 4
	cases = append(cases, badKey)
	parsed, err := ec.FromDER(sig[37:])
	if err != nil {
		t.Fatal(err)
	}
	parsed.S = new(big.Int).Sub(ec.S256().N, parsed.S)
	highDER, err := parsed.ToDER()
	if err != nil {
		t.Fatal(err)
	}
	cases = append(cases, append(append([]byte{}, sig[:37]...), highDER...))
	for _, malformed := range cases {
		_, err := VerifyWithKeys("v3.7.1", checksums, malformed, []*ec.PublicKey{key.PubKey()})
		if !errors.Is(err, ErrMalformedSignature) {
			t.Fatalf("got %v, want ErrMalformedSignature", err)
		}
	}
}

func TestOutOfRangeScalarsAreMalformed(t *testing.T) {
	key, checksums, sig := testSignature(t)
	valid, err := ec.FromDER(sig[37:])
	if err != nil {
		t.Fatal(err)
	}
	values := []struct {
		name  string
		value *big.Int
	}{
		{"zero", big.NewInt(0)},
		{"order", new(big.Int).Set(ec.S256().N)},
		{"order plus one", new(big.Int).Add(ec.S256().N, big.NewInt(1))},
	}
	for _, position := range []string{"R", "S"} {
		for _, test := range values {
			t.Run(position+" "+test.name, func(t *testing.T) {
				r, s := new(big.Int).Set(valid.R), new(big.Int).Set(valid.S)
				if position == "R" {
					r.Set(test.value)
				} else {
					s.Set(test.value)
				}
				encoded := append(append([]byte{}, sig[:37]...), testDER(r, s)...)
				if _, err := VerifyWithKeys("v3.7.1", checksums, encoded, []*ec.PublicKey{key.PubKey()}); !errors.Is(err, ErrMalformedSignature) {
					t.Fatalf("VerifyWithKeys error = %v, want ErrMalformedSignature", err)
				}
			})
		}
	}
}

func testDER(r, s *big.Int) []byte {
	integer := func(value *big.Int) []byte {
		encoded := value.Bytes()
		if len(encoded) == 0 {
			encoded = []byte{0}
		} else if encoded[0]&0x80 != 0 {
			encoded = append([]byte{0}, encoded...)
		}
		return append([]byte{2, byte(len(encoded))}, encoded...)
	}
	body := append(integer(r), integer(s)...)
	return append([]byte{0x30, byte(len(body))}, body...)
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

func TestProtoWalletInterop(t *testing.T) {
	root := testKey(t)
	w, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: root})
	if err != nil {
		t.Fatal(err)
	}
	args := wallet.GetPublicKeyArgs{EncryptionArgs: WalletParameters(false, "")}
	pubResult, err := w.GetPublicKey(t.Context(), args, WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	forSelf, notForSelf := true, false
	selfKey, err := w.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{EncryptionArgs: WalletParameters(false, ""), ForSelf: &forSelf}, WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	notSelfKey, err := w.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{EncryptionArgs: WalletParameters(false, ""), ForSelf: &notForSelf}, WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(selfKey.PublicKey.Compressed(), notSelfKey.PublicKey.Compressed()) {
		t.Fatal("self counterparty derivation changed with forSelf")
	}
	data := Message("v3.7.1", []byte("checksums\n"))
	sigResult, err := w.CreateSignature(t.Context(), wallet.CreateSignatureArgs{EncryptionArgs: WalletParameters(false, ""), Data: data}, WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := Encode(pubResult.PublicKey, sigResult.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWithKeys("v3.7.1", []byte("checksums\n"), encoded, []*ec.PublicKey{pubResult.PublicKey}); err != nil {
		t.Fatalf("VerifyWithKeys: %v", err)
	}
	digest := sha256.Sum256(data)
	if !sigResult.Signature.Verify(digest[:], pubResult.PublicKey) {
		t.Fatal("wallet signature did not verify")
	}
}

func TestRandomInputDoesNotPanic(t *testing.T) {
	key := testKey(t)
	for size := 0; size < 128; size++ {
		input := bytes.Repeat([]byte{byte(size)}, size)
		_, _ = VerifyWithKeys("v3.7.1", nil, input, []*ec.PublicKey{key.PubKey()})
	}
}
