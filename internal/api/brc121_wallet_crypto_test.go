package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBRC121JournalDoesNotPersistPayerIdentity(t *testing.T) {
	f := newBRC121Fix(t, 100)
	identity := hex.EncodeToString(f.payer.identity.PubKey().Compressed())
	w := f.serve(brc121Path, "10.0.0.1:1", f.payment(t, 100, brc121Pay{}))
	if w.Code != http.StatusOK {
		t.Fatalf("payment status=%d body=%s", w.Code, w.Body.String())
	}
	assertTreeOmits(t, f.dir, identity)
}

func (f *fakeBRC121Wallet) Encrypt(_ context.Context, args sdk.EncryptArgs, _ string) (*sdk.EncryptResult, error) {
	ciphertext := append(sdk.BytesList(nil), args.Plaintext...)
	slices.Reverse(ciphertext)
	return &sdk.EncryptResult{Ciphertext: ciphertext}, nil
}

func (f *fakeBRC121Wallet) Decrypt(_ context.Context, args sdk.DecryptArgs, _ string) (*sdk.DecryptResult, error) {
	plaintext := append(sdk.BytesList(nil), args.Ciphertext...)
	slices.Reverse(plaintext)
	return &sdk.DecryptResult{Plaintext: plaintext}, nil
}

func (f *fakeBRC121Wallet) decryptEarningsInstructions(ctx context.Context, custom, originator string) (anvilwallet.EarningsDerivation, error) {
	var envelope struct {
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal([]byte(custom), &envelope); err != nil {
		return anvilwallet.EarningsDerivation{}, err
	}
	ciphertext, err := base64.RawStdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil {
		return anvilwallet.EarningsDerivation{}, err
	}
	decrypted, err := f.Decrypt(ctx, sdk.DecryptArgs{Ciphertext: ciphertext}, originator)
	if err != nil {
		return anvilwallet.EarningsDerivation{}, err
	}
	var derivation anvilwallet.EarningsDerivation
	err = json.Unmarshal(decrypted.Plaintext, &derivation)
	return derivation, err
}
