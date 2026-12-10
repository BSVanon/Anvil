package api

import (
	"context"
	"errors"
	"testing"

	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
)

func TestStorageUploadCompletesWhenDrainFlipsAfterAdmission(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	client := payingClient(t, brc105BuiltValid)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	f.srv.beforeStorageCharge = func() {
		entered <- struct{}{}
		<-release
	}
	data := randomBytes(t, 4096)
	result := make(chan error, 1)
	go func() {
		published, err := stockStorageUploader(t, f, client).PublishFile(context.Background(),
			sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
		if err == nil && !published.Published {
			err = errors.New("upload was not published")
		}
		result <- err
	}()
	<-entered
	f.srv.setStorageDraining(true)
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("charged upload after drain = %v", err)
	}
	if paid := f.wallet.internalized(); len(paid) != 1 {
		t.Fatalf("internalized payments = %v, want exactly one", paid)
	}
	if st := f.store.Status(); st.FileCount != 1 {
		t.Fatalf("charged upload did not complete: %+v", st)
	}
}

func TestStorageRenewCompletesWhenDrainFlipsAfterAdmission(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	client := payingClient(t, brc105BuiltValid)
	up, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	f.srv.beforeStorageCharge = func() {
		entered <- struct{}{}
		<-release
	}
	result := make(chan error, 1)
	go func() {
		renewed, err := up.RenewFile(context.Background(), uhrpURL, 60)
		if err == nil && renewed.NewExpiryTime <= before.Expiry {
			err = errors.New("renewal was not applied")
		}
		result <- err
	}()
	<-entered
	f.srv.setStorageDraining(true)
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("charged renewal after drain = %v", err)
	}
	if paid := f.wallet.internalized(); len(paid) != 2 {
		t.Fatalf("internalized payments = %v, want upload and renewal", paid)
	}
	after, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || after.Expiry <= before.Expiry {
		t.Fatalf("charged renewal was not applied: %+v ok=%v err=%v", after, ok, err)
	}
}
