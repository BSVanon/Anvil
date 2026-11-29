package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type walletRoundTripper struct {
	t             *testing.T
	wallet        *sdk.ProtoWallet
	signingWallet *sdk.ProtoWallet
	tag           string
	checksums     []byte
	requests      int
}

func (f *walletRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Helper()
	f.requests++
	if got := req.Header.Get("Originator"); got != anvilrelease.WalletOriginator {
		f.t.Fatalf("Originator = %q", got)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	var result any
	switch req.URL.Path {
	case "/getPublicKey":
		var args sdk.GetPublicKeyArgs
		if err := json.Unmarshal(body, &args); err != nil {
			f.t.Fatal(err)
		}
		if !args.Privileged || args.ProtocolID != anvilrelease.WalletProtocol || args.KeyID != anvilrelease.WalletKeyID || args.Counterparty.Type != sdk.CounterpartyTypeSelf {
			f.t.Fatalf("wallet request did not use release parameters: %+v", args)
		}
		result, err = f.wallet.GetPublicKey(context.Background(), args, anvilrelease.WalletOriginator)
	case "/createSignature":
		var args sdk.CreateSignatureArgs
		if err := json.Unmarshal(body, &args); err != nil {
			f.t.Fatal(err)
		}
		if !args.Privileged || args.PrivilegedReason != walletSignReason(f.tag, f.checksums) || !bytes.Equal(args.Data, anvilrelease.Message(f.tag, f.checksums)) || args.ProtocolID != anvilrelease.WalletProtocol || args.KeyID != anvilrelease.WalletKeyID || args.Counterparty.Type != sdk.CounterpartyTypeSelf {
			f.t.Fatalf("signature request did not use release parameters: %+v", args)
		}
		signer := f.signingWallet
		if signer == nil {
			signer = f.wallet
		}
		result, err = signer.CreateSignature(context.Background(), args, anvilrelease.WalletOriginator)
	default:
		f.t.Fatalf("unexpected wallet request %s", req.URL.Path)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		f.t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(encoded)), Header: make(http.Header)}, nil
}

func TestReleaseSignWalletRefusesUntrustedKeyBeforeSigning(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	proto, err := sdk.NewProtoWallet(sdk.ProtoWalletArgs{Type: sdk.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	fake := &walletRoundTripper{t: t, wallet: proto}
	oldTransport := walletHTTPTransport
	walletHTTPTransport = fake
	t.Cleanup(func() { walletHTTPTransport = oldTransport })
	outPath := t.TempDir() + "/checksums.txt.sig"
	var output bytes.Buffer
	err = releaseSignWallet(defaultWalletURL, "v3.7.1", []byte("hash  file\n"), outPath, false, &output)
	if err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("releaseSignWallet error = %v", err)
	}
	if fake.requests != 1 {
		t.Fatalf("wallet requests = %d, want 1", fake.requests)
	}
	if output.Len() != 0 {
		t.Fatalf("unexpected output %q", output.String())
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("signature file exists or stat failed: %v", err)
	}
}

func TestReleaseSignWalletVerifiesBeforeWriting(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	proto, err := sdk.NewProtoWallet(sdk.ProtoWalletArgs{Type: sdk.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	other, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherProto, err := sdk.NewProtoWallet(sdk.ProtoWalletArgs{Type: sdk.ProtoWalletArgsTypePrivateKey, PrivateKey: other})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := proto.GetPublicKey(t.Context(), sdk.GetPublicKeyArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "Show Anvil release signing key")}, anvilrelease.WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	fake := &walletRoundTripper{t: t, wallet: proto, signingWallet: otherProto, tag: "v3.7.1", checksums: []byte("hash  file\n")}
	oldTransport, oldKeys := walletHTTPTransport, releaseTrustedKeys
	walletHTTPTransport = fake
	releaseTrustedKeys = func() ([]*ec.PublicKey, error) { return []*ec.PublicKey{pub.PublicKey}, nil }
	t.Cleanup(func() { walletHTTPTransport, releaseTrustedKeys = oldTransport, oldKeys })
	dir := t.TempDir()
	checksumsPath := dir + "/checksums.txt"
	if err := os.WriteFile(checksumsPath, fake.checksums, 0600); err != nil {
		t.Fatal(err)
	}
	outPath := checksumsPath + ".sig"
	err = runReleaseCommand([]string{"sign", "--wallet", "--tag", fake.tag, checksumsPath}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "did not verify") {
		t.Fatalf("releaseSignWallet error = %v", err)
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("signature file exists or stat failed: %v", err)
	}
}

func TestReleaseSignWalletWritesVerifiableSignature(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	proto, err := sdk.NewProtoWallet(sdk.ProtoWalletArgs{Type: sdk.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := proto.GetPublicKey(t.Context(), sdk.GetPublicKeyArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "Show Anvil release signing key")}, anvilrelease.WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	checksums := []byte("hash  file\n")
	fake := &walletRoundTripper{t: t, wallet: proto, tag: "v3.7.1", checksums: checksums}
	oldTransport, oldKeys := walletHTTPTransport, releaseTrustedKeys
	walletHTTPTransport = fake
	releaseTrustedKeys = func() ([]*ec.PublicKey, error) { return []*ec.PublicKey{pub.PublicKey}, nil }
	t.Cleanup(func() { walletHTTPTransport, releaseTrustedKeys = oldTransport, oldKeys })
	outPath := t.TempDir() + "/checksums.txt.sig"
	var output bytes.Buffer
	if err := releaseSignWallet(defaultWalletURL, fake.tag, checksums, outPath, false, &output); err != nil {
		t.Fatal(err)
	}
	wantOutput := "approve only a request from anvil-release with reason: " + walletSignReason(fake.tag, checksums) + "\n" + publicKeyHex(pub.PublicKey) + "\n"
	if output.String() != wantOutput {
		t.Fatalf("output = %q, want %q", output.String(), wantOutput)
	}
	contents, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := anvilrelease.ParseSigFile(contents)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := anvilrelease.VerifyWithKeys(fake.tag, checksums, sig, []*ec.PublicKey{pub.PublicKey}); err != nil {
		t.Fatalf("wallet signature did not verify: %v", err)
	}
}

func TestReleaseWalletURLIsLoopbackOnly(t *testing.T) {
	if _, err := newReleaseWallet("https://example.com"); err == nil {
		t.Fatal("non-loopback URL was accepted")
	}
	if _, err := newReleaseWallet("http://[::1]:3321"); err != nil {
		t.Fatalf("IPv6 loopback URL was rejected: %v", err)
	}
}
