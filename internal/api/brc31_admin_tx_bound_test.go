package api

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type capturingAdminTransport struct {
	inner  http.RoundTripper
	status atomic.Int64
}

func (t *capturingAdminTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.inner.RoundTrip(request)
	if response != nil {
		t.status.Store(int64(response.StatusCode))
	}
	return response, err
}

func transactionOfSize(t *testing.T, size int) []byte {
	t.Helper()
	locking := make(script.Script, size-32)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	for range 3 {
		raw := tx.Bytes()
		if len(raw) == size {
			return raw
		}
		next := len(locking) + size - len(raw)
		if next < 0 {
			t.Fatalf("cannot construct %d-byte transaction", size)
		}
		locking = make(script.Script, next)
		tx.Outputs[0].LockingScript = &locking
	}
	t.Fatalf("transaction serialization did not converge on %d bytes", size)
	return nil
}

func fetchBRC31Raw(t *testing.T, client *authhttp.AuthFetch, method, path string, body []byte) (int, string) {
	t.Helper()
	response, err := client.Fetch(context.Background(), "http://admin.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: method,
		Headers: map[string]string{
			"Content-Type": "application/octet-stream",
		},
		Body: body,
	})
	if err != nil {
		t.Fatalf("AuthFetch %s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(raw)
}

func TestAdminTxBRC31PutAccepts32MiBAndRejectsOneByteMore(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, operatorHex, operatorWallet := newKeyWallet(t)
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		TxFolder: txsource.NewFolderSource(folder, maxAdminBRC31TxBody, nil),
		Admin: AdminConfig{
			OperatorKeys: []string{operatorHex},
			TxFolder:     folder, DataDir: dataDir, TxFolderMaxBytes: maxAdminBRC31TxBody,
		},
	})
	t.Cleanup(srv.Close)
	transport := &capturingAdminTransport{inner: adminHandlerTransport{handler: srv.Handler()}}
	client := authhttp.New(operatorWallet, authhttp.WithHttpClientTransport(transport))
	raw := transactionOfSize(t, int(maxAdminBRC31TxBody))
	if len(raw) != int(maxAdminBRC31TxBody) {
		t.Fatalf("fixture length = %d, want %d", len(raw), maxAdminBRC31TxBody)
	}
	txid := txsource.TxID(raw)

	status, body := fetchBRC31RawWithStatus(t, client, transport, http.MethodPut, "/admin/tx/"+txid, raw)
	if status != http.StatusOK || !containsTxStatus(t, []byte(body), txsource.StatusWritten) {
		t.Fatalf("32 MiB PUT = %d %s, want written", status, body)
	}

	transport.status.Store(0)
	response, err := client.Fetch(context.Background(), "http://admin.invalid/admin/tx/"+txid, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPut, Headers: map[string]string{"Content-Type": "application/octet-stream"}, Body: append(raw, 0),
	})
	if response != nil {
		_ = response.Body.Close()
	}
	if got := int(transport.status.Load()); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("32 MiB + 1 PUT = %d (client error %v), want 413", got, err)
	}
}

func fetchBRC31RawWithStatus(t *testing.T, client *authhttp.AuthFetch, transport *capturingAdminTransport, method, path string, body []byte) (int, string) {
	t.Helper()
	response, err := client.Fetch(context.Background(), "http://admin.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: method,
		Headers: map[string]string{
			"Content-Type": "application/octet-stream",
		},
		Body: body,
	})
	if err != nil {
		t.Fatalf("AuthFetch %s %s after HTTP status %d: %v", method, path, transport.status.Load(), err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(raw)
}
