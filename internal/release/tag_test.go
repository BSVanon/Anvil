package release

import (
	"bytes"
	"errors"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestValidTagGrammar(t *testing.T) {
	valid := []string{
		"v0.0.0",
		"v3.7.1",
		"v123456789.999999999.1",
	}
	for _, tag := range valid {
		if err := ValidTag(tag); err != nil {
			t.Errorf("ValidTag(%q) = %v", tag, err)
		}
	}

	invalid := []string{
		"3.7.1",
		"v3.7.1\n",
		"v3.7.1\r",
		"v3.7.\x00",
		"v3.7.1#notes",
		"v3/7/1",
		"v3.7.1-rc1",
		"v03.7.1",
		"v3.07.1",
		"v3.7.01",
		"v1234567890.7.1",
	}
	for _, tag := range invalid {
		if err := ValidTag(tag); !errors.Is(err, ErrInvalidTag) {
			t.Errorf("ValidTag(%q) = %v, want ErrInvalidTag", tag, err)
		}
	}
}

func TestSigningBoundariesRejectInvalidTagFirst(t *testing.T) {
	if _, err := Sign("3.7.1", nil, nil); !errors.Is(err, ErrInvalidTag) {
		t.Fatalf("Sign returned %v, want ErrInvalidTag before nil-key error", err)
	}
	if _, err := Verify("3.7.1", nil, nil); !errors.Is(err, ErrInvalidTag) {
		t.Fatalf("Verify returned %v, want ErrInvalidTag before trusted-key lookup", err)
	}
	if _, err := VerifyWithKeys("3.7.1", nil, nil, nil); !errors.Is(err, ErrInvalidTag) {
		t.Fatalf("VerifyWithKeys returned %v, want ErrInvalidTag before signature parsing", err)
	}
}

func TestNewlineMessageCollisionCannotVerify(t *testing.T) {
	key, err := ec.PrivateKeyFromHex(testPrivateKeyHex)
	if err != nil {
		t.Fatal(err)
	}
	originalTag := "v3.7.1"
	originalChecksums := []byte("first signed line\nsecond signed line\n")
	shiftedTag := originalTag + "\nfirst signed line"
	shiftedChecksums := []byte("second signed line\n")
	if !bytes.Equal(Message(originalTag, originalChecksums), Message(shiftedTag, shiftedChecksums)) {
		t.Fatal("test setup no longer creates the historical byte collision")
	}
	sig, err := Sign(originalTag, originalChecksums, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWithKeys(shiftedTag, shiftedChecksums, sig, []*ec.PublicKey{key.PubKey()}); !errors.Is(err, ErrInvalidTag) {
		t.Fatalf("colliding invalid tag returned %v, want ErrInvalidTag", err)
	}
}
