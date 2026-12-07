package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// Wallet recovery treats the basket as the record of a finalized advert, so a
// tagged output must prove it is this object's: the five PushDrop fields name
// this host, hash, URL and size, the tags carry the exact object tag, and a
// renewal successor spends the current advert and carries a later expiry.
// Each test plants one plausible but wrong output and then asks for a renewal
// with the wallet refusing to create: the wrong output is not adopted (the
// renewal reaches CreateAction and fails), nothing succeeds, and the current
// advert and expiry stay as they were.

func objectTag(id string) string { return "object_identifier_" + hex.EncodeToString([]byte(id)) }

// plantRefusalRenew asks for a renewal while CreateAction refuses and checks
// that the planted output was not adopted in its place.
func plantRefusalRenew(t *testing.T, f *storageUploadFixture, before filestorage.Object, uhrpURL string) {
	t.Helper()
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	f.wallet.failCreate.Store(true)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 30,
	})
	f.wallet.failCreate.Store(false)
	if status == http.StatusOK || answer["status"] == "success" || answer["newExpiryTime"] != nil {
		t.Fatalf("renew adopted a planted output: %d %#v", status, answer)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d (a real renewal attempted, no adoption)", got, createBefore+1)
	}
	if got := f.wallet.signCalls.Load(); got != signBefore {
		t.Fatalf("SignAction calls = %d, want %d", got, signBefore)
	}
	after, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || after.Expiry != before.Expiry || after.AdvertOutpoint != before.AdvertOutpoint ||
		string(after.AdvertBEEF) != string(before.AdvertBEEF) || after.PendingAdvertOutpoint != "" {
		t.Fatalf("current advert changed: %+v (ok=%v err=%v), want %+v", after, ok, err, before)
	}
}

// A foreign object's advert, tagged with this object's tag, names another
// hash and URL: refused. Here the lineage check refuses first (the foreign
// advert does not spend this object's current advert); the five-field match
// is proven on its own by ValidateUHRPAdvertFields' unit test (blocklist_test.go)
// and on the renewal path by TestWalletRecoveryRefusesForeignSuccessorOutput.
func TestWalletRecoveryRefusesForeignObjectOutput(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("this object"))
	minter := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", nil)
	otherHash := sha256.Sum256([]byte("another object"))
	foreign := filestorage.Object{ID: "foreign-object", Hash: hex.EncodeToString(otherHash[:]), Size: before.Size, Expiry: before.Expiry + 3600}
	if _, _, err := minter.Mint(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	f.wallet.mu.Lock()
	retagged := 0
	for key, stored := range f.wallet.outputs {
		if storageTagsMatch(stored.output.Tags, []string{objectTag(foreign.ID)}, sdkwallet.QueryModeAll) {
			stored.output.Tags = append(stored.output.Tags, objectTag(before.ID))
			f.wallet.outputs[key] = stored
			retagged++
		}
	}
	f.wallet.mu.Unlock()
	if retagged != 1 {
		t.Fatalf("retagged %d foreign outputs, want 1", retagged)
	}
	plantRefusalRenew(t, f, before, uhrpURL)
}

// A transaction in true successor shape (it spends this object's current
// advert, carries a later expiry and this object's tag) whose fields name a
// foreign hash passes the lineage check: only the five-field match refuses
// it. Only the hash differs here: the URL is derived from the object ID, which
// is unchanged.
func TestWalletRecoveryRefusesForeignSuccessorOutput(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("foreign successor"))
	minter := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", nil)
	otherHash := sha256.Sum256([]byte("another object's bytes"))
	foreign := before
	foreign.Hash = hex.EncodeToString(otherHash[:])
	if _, _, err := minter.MintRenewal(context.Background(), foreign, before.Expiry+3600); err != nil {
		t.Fatal(err)
	}
	plantRefusalRenew(t, f, before, uhrpURL)
}

// A second valid advert for this object that does not spend the current one
// is no successor, however late its expiry.
func TestWalletRecoveryRefusesNonSuccessorOutput(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("non successor"))
	minter := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", nil)
	later := before
	later.Expiry += 3600
	if _, _, err := minter.Mint(context.Background(), later); err != nil {
		t.Fatal(err)
	}
	plantRefusalRenew(t, f, before, uhrpURL)
}

// A transaction that spends the current advert but carries an earlier expiry
// would move the object backwards: refused.
func TestWalletRecoveryRefusesEarlierExpirySuccessor(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("earlier expiry"))
	minter := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", nil)
	if _, _, err := minter.MintRenewal(context.Background(), before, before.Expiry-600); err != nil {
		t.Fatal(err)
	}
	plantRefusalRenew(t, f, before, uhrpURL)
}
