package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type oversizedMemberNodeStorage struct {
	engine.Storage
	reads atomic.Int64
}

type unavailableMemberNodeStorage struct{ oversizedMemberNodeStorage }

func (s *unavailableMemberNodeStorage) GASPNodeSize(context.Context, *chainhash.Hash) (int64, int64, error) {
	return 0, 0, leveldb.ErrNotFound
}

func (s *oversizedMemberNodeStorage) GASPNodeSize(context.Context, *chainhash.Hash) (int64, int64, error) {
	return v3engine.MaxMemberGASPNodeResponseBytes, 0, nil
}

func (s *oversizedMemberNodeStorage) FindOutput(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error) {
	s.reads.Add(1)
	return nil, engine.ErrNotFound
}

func TestStoredOversizeMemberNodeGetsSignedRefusalBeforeHydration(t *testing.T) {
	storage := &oversizedMemberNodeStorage{}
	guard := routeguard.New(64<<20, 4, 4, time.Second)
	handlers := v3engine.NewHandlers(&engine.Engine{Storage: storage})
	handlers.Guard = guard
	var reservedAtHandlerReturn atomic.Int64
	foreign := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.MemberRequestForeignGASPNode(w, r)
		reservedAtHandlerReturn.Store(guard.Reserved())
	})
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, memberHex, memberWallet := newKeyWallet(t)
	server := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		MemberGASP: MemberGASPConfig{SyncResponse: http.NotFoundHandler(), ForeignNode: foreign, AllowedPeers: []string{memberHex}},
	})
	server.brc31BodyGuard = guard
	t.Cleanup(server.Close)
	client := authhttp.New(memberWallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: server.Handler()}))
	txid := transaction.NewTransaction().TxID()
	response, err := client.Fetch(context.Background(), "http://oversize-member.invalid/member/requestForeignGASPNode", &authhttp.SimplifiedFetchRequestOptions{
		Method:  http.MethodPost,
		Headers: map[string]string{"Content-Type": "application/json", "X-BSV-Topic": "tm_oversize"},
		Body:    []byte(`{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != v3engine.MemberGASPNodeTooLargeStatus {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("oversize member node = %d %q", response.StatusCode, body)
	}
	if reads := storage.reads.Load(); reads != 0 {
		t.Fatalf("oversize member node hydrated storage %d times", reads)
	}
	if reserved := reservedAtHandlerReturn.Load(); reserved <= 0 || reserved > 1<<20 {
		t.Fatalf("signed oversize refusal reservation = %d", reserved)
	}
	if reserved := guard.Reserved(); reserved != 0 {
		t.Fatalf("guard reservation leaked after refusal: %d", reserved)
	}
}

func TestMissingMemberNodeSizeGetsSignedTransientResponse(t *testing.T) {
	storage := &unavailableMemberNodeStorage{}
	guard := routeguard.New(64<<20, 4, 4, time.Second)
	handlers := v3engine.NewHandlers(&engine.Engine{Storage: storage})
	handlers.Guard = guard
	foreign := http.HandlerFunc(handlers.MemberRequestForeignGASPNode)
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, memberHex, memberWallet := newKeyWallet(t)
	server := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		MemberGASP: MemberGASPConfig{SyncResponse: http.NotFoundHandler(), ForeignNode: foreign, AllowedPeers: []string{memberHex}},
	})
	server.brc31BodyGuard = guard
	t.Cleanup(server.Close)
	client := authhttp.New(memberWallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: server.Handler()}))
	txid := transaction.NewTransaction().TxID()
	response, err := client.Fetch(t.Context(), "http://transient-member.invalid/member/requestForeignGASPNode", &authhttp.SimplifiedFetchRequestOptions{
		Method:  http.MethodPost,
		Headers: map[string]string{"Content-Type": "application/json", "X-BSV-Topic": "tm_transient"},
		Body:    []byte(`{"graphID":"` + txid.String() + `.0","txid":"` + txid.String() + `","outputIndex":0,"metadata":false}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != v3engine.MemberGASPNodeSizeUnavailableStatus {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("missing-size member node = %d %q", response.StatusCode, body)
	}
	if reads := storage.reads.Load(); reads != 0 {
		t.Fatalf("missing-size member node hydrated storage %d times", reads)
	}
	if reserved := guard.Reserved(); reserved != 0 {
		t.Fatalf("guard reservation leaked after transient response: %d", reserved)
	}
}

func TestSignedMemberNodeOverEightMiBStaysWithinGuardAccounting(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}

	locking := script.Script{script.OpFALSE, script.OpRETURN}
	locking = append(locking, []byte(strings.Repeat("x", int(routeguard.MaxBEEFBody)-(2<<10)))...)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &locking})
	if len(tx.Bytes()) <= 8<<20 {
		t.Fatalf("raw transaction = %d bytes, want over 8 MiB", len(tx.Bytes()))
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	topic := "tm_large_member_node"
	if err := store.InsertOutputs(provenance.WithIngress(t.Context(), provenance.IngressMember), topic, tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}

	guard := routeguard.New(192<<20, 4, 4, time.Second)
	handlers := v3engine.NewHandlers(&engine.Engine{Storage: store})
	handlers.Guard = guard
	var reservedAtHandlerReturn atomic.Int64
	foreign := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.MemberRequestForeignGASPNode(w, r)
		reservedAtHandlerReturn.Store(guard.Reserved())
	})
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, memberHex, memberWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		MemberGASP: MemberGASPConfig{SyncResponse: http.NotFoundHandler(), ForeignNode: foreign, AllowedPeers: []string{memberHex}},
	})
	srv.brc31BodyGuard = guard
	t.Cleanup(srv.Close)
	client := authhttp.New(memberWallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: srv.Handler()}))
	response, err := client.Fetch(context.Background(), "http://large-member.invalid/member/requestForeignGASPNode", &authhttp.SimplifiedFetchRequestOptions{
		Method:  http.MethodPost,
		Headers: map[string]string{"Content-Type": "application/json", "X-BSV-Topic": topic},
		Body:    []byte(`{"graphID":"` + tx.TxID().String() + `.0","txid":"` + tx.TxID().String() + `","outputIndex":0,"metadata":false}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("large member node = %d, bytes=%d, err=%v", response.StatusCode, len(body), err)
	}
	if got, wantAtLeast := reservedAtHandlerReturn.Load(), int64(3*len(body)); got < wantAtLeast {
		t.Fatalf("signed response reservation = %d, want at least %d for encoded JSON, signing buffer and auth payload", got, wantAtLeast)
	}
	if got := guard.Reserved(); got != 0 {
		t.Fatalf("guard reservation leaked after response: %d", got)
	}
}
