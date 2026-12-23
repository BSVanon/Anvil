package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestAdvertRechecksOperatorAfterLockWait(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, _ := newKeyWallet(t)
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	adv := federation.NewAdvertiser(nodeWallet, "https://node.example", federation.NewSHIPStorage(db), federation.NewSLAPStorage(db), storage.New(db))
	dir := t.TempDir()
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		OperatorKeys: []string{oldHex},
		Advertisements: &AdminAdvertisements{
			Advertiser: adv, DataDir: dir, Poster: nodepost.Open(dir, 0, nodepost.Dependencies{}), Submit: func(context.Context, overlay.TaggedBEEF) error {
				t.Error("rotated operator reached submission")
				return nil
			},
		},
	}})
	t.Cleanup(srv.Close)
	waiting := make(chan struct{})
	srv.admin.beforeAdvertLock = func() { close(waiting) }
	unlock := adv.LockAdvertisementActions()
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	type outcome struct {
		status int
		err    error
	}
	done := make(chan outcome, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	go func() {
		client := directAdminClient(oldWallet, srv)
		response, err := client.Fetch(ctx, "http://admin.invalid/admin/adverts/revoke", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"stale":true}`),
		})
		if err != nil {
			done <- outcome{err: err}
			return
		}
		defer response.Body.Close()
		done <- outcome{status: response.StatusCode}
	}()
	select {
	case <-waiting:
	case answer := <-done:
		t.Fatalf("request did not reach advert lock: %+v", answer)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	srv.admin.replaceOperatorKeys([]string{newHex})
	unlock()
	locked = false
	select {
	case answer := <-done:
		if answer.err != nil || answer.status != http.StatusForbidden {
			t.Fatalf("rotated operator reached revoke: %+v, want HTTP 403", answer)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
