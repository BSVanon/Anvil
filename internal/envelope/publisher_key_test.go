package envelope

import (
	"encoding/hex"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestCanonicalPubkeyHexAcrossEncodings(t *testing.T) {
	for i := 0; i < 8; i++ { // both Y parities
		key, _ := ec.NewPrivateKey()
		pub := key.PubKey()
		want := hex.EncodeToString(pub.Compressed())
		for _, form := range []string{hex.EncodeToString(pub.Compressed()), hex.EncodeToString(pub.Uncompressed())} {
			if got, ok := canonicalPubkeyHex(form); !ok || got != want {
				t.Fatalf("canonical(%s) = %q, %v; want %s", form, got, ok, want)
			}
		}
		other, _ := ec.NewPrivateKey()
		if samePublisher(hex.EncodeToString(pub.Uncompressed()), hex.EncodeToString(other.PubKey().Compressed())) {
			t.Fatal("different keys compared equal")
		}
	}
	if _, ok := canonicalPubkeyHex("zz"); ok {
		t.Fatal("garbage accepted")
	}
}
