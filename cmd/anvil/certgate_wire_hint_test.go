package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type hintWireTransport func(*http.Request) (*http.Response, error)

func (f hintWireTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type hintWireSource map[string]*transaction.Transaction

func (s hintWireSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	if tx := s[txid]; tx != nil {
		return tx, nil
	}
	return nil, errors.New("missing")
}

func (hintWireSource) TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error) {
	return spendwatch.UnminedTransactionHeight, nil
}

func TestWireCertificateGateGenuineHintRevokes(t *testing.T) {
	lock := script.Script{script.OpTRUE}
	source := transaction.NewTransaction()
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: source.TxID(), SourceTxOutIndex: 0, UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	outpoint := source.TxID().String() + "_0"

	old := http.DefaultTransport
	http.DefaultTransport = hintWireTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: "http://woc.invalid"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	spends := &spendVerification{providers: providers}
	spends.verify = spendwatch.ScriptVerifier(hintWireSource{
		source.TxID().String(): source, spend.TxID().String(): spend,
	})
	certifier, _ := ec.NewPrivateKey()
	subject, _ := ec.NewPrivateKey()
	typ := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	cfg := &config.Config{CertGate: config.CertGateConfig{
		Certifiers: []string{hex.EncodeToString(certifier.PubKey().Compressed())}, Types: []string{typ}, RevocationCheck: "strict",
	}}
	gate, watch, stop := wireCertificateGate(cfg, nil, spends, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer stop()
	identity := hex.EncodeToString(subject.PubKey().Compressed())
	if err := gate.RestoreAdmission(t.Context(), identity, outpoint); err != nil {
		t.Fatalf("restore admission: %v", err)
	}
	revoked := make(chan string, 1)
	gate.OnRevoke("test", func(identity string) { revoked <- identity })
	watch.Hint(outpoint, spend.TxID().String())
	select {
	case got := <-revoked:
		if got != identity {
			t.Fatalf("revoked identity=%q, want %q", got, identity)
		}
	case <-time.After(time.Second):
		t.Fatal("genuine Hint did not revoke through the wired gate verifier")
	}
	if gate.AdmissionMatches(identity, outpoint) {
		t.Fatal("revoked hinted admission remains pinned")
	}
}
