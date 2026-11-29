package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type walletCall struct {
	path string
	body []byte
}

type walletCallTransport struct {
	t       *testing.T
	calls   []walletCall
	respond func(walletCall) (*http.Response, error)
}

func (f *walletCallTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	call := walletCall{path: req.URL.Path, body: body}
	f.calls = append(f.calls, call)
	if req.Header.Get("Originator") != anvilrelease.WalletOriginator {
		f.t.Fatalf("Originator = %q", req.Header.Get("Originator"))
	}
	return f.respond(call)
}

func walletResponse(t *testing.T, status int, value any) *http.Response {
	t.Helper()
	var body []byte
	if text, ok := value.(string); ok {
		body = []byte(text)
	} else {
		var err error
		body, err = json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}
}

func testProtoWallet(t *testing.T) *sdk.ProtoWallet {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := sdk.NewProtoWallet(sdk.ProtoWalletArgs{Type: sdk.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return wallet
}

func useWalletTransport(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	old := walletHTTPTransport
	walletHTTPTransport = transport
	t.Cleanup(func() { walletHTTPTransport = old })
}

func useTrustedKeys(t *testing.T, keys []*ec.PublicKey) {
	t.Helper()
	old := releaseTrustedKeys
	releaseTrustedKeys = func() ([]*ec.PublicKey, error) { return keys, nil }
	t.Cleanup(func() { releaseTrustedKeys = old })
}

func decodeWalletCall(t *testing.T, call walletCall) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(call.body, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func requireReleaseParameters(t *testing.T, call walletCall) {
	t.Helper()
	fields := decodeWalletCall(t, call)
	if string(fields["protocolID"]) != `[2,"anvil release signing"]` || string(fields["keyID"]) != `"1"` || string(fields["counterparty"]) != `"self"` || string(fields["privileged"]) != "true" {
		t.Fatalf("release request = %s", call.body)
	}
}

func TestReleaseWalletKeyPrintsKeysAndProvesPossession(t *testing.T) {
	wallet := testProtoWallet(t)
	transport := &walletCallTransport{t: t}
	transport.respond = func(call walletCall) (*http.Response, error) {
		switch call.path {
		case "/getPublicKey":
			var args sdk.GetPublicKeyArgs
			if err := json.Unmarshal(call.body, &args); err != nil {
				t.Fatal(err)
			}
			result, err := wallet.GetPublicKey(context.Background(), args, anvilrelease.WalletOriginator)
			if err != nil {
				t.Fatal(err)
			}
			return walletResponse(t, http.StatusOK, result), nil
		case "/createSignature":
			var args sdk.CreateSignatureArgs
			if err := json.Unmarshal(call.body, &args); err != nil {
				t.Fatal(err)
			}
			result, err := wallet.CreateSignature(context.Background(), args, anvilrelease.WalletOriginator)
			if err != nil {
				t.Fatal(err)
			}
			return walletResponse(t, http.StatusOK, result), nil
		default:
			t.Fatalf("wallet path = %q", call.path)
			return nil, nil
		}
	}
	useWalletTransport(t, transport)
	useTrustedKeys(t, nil)

	var output bytes.Buffer
	if err := releaseWalletKey(nil, &output); err != nil {
		t.Fatal(err)
	}
	if len(transport.calls) != 3 {
		t.Fatalf("wallet calls = %d", len(transport.calls))
	}
	identity := decodeWalletCall(t, transport.calls[0])
	if string(identity["identityKey"]) != "true" {
		t.Fatalf("identity request = %s", transport.calls[0].body)
	}
	if _, ok := identity["protocolID"]; ok {
		t.Fatalf("identity request included protocolID: %s", transport.calls[0].body)
	}
	if _, ok := identity["privileged"]; ok {
		t.Fatalf("identity request included privileged: %s", transport.calls[0].body)
	}
	requireReleaseParameters(t, transport.calls[1])
	requireReleaseParameters(t, transport.calls[2])
	proof := decodeWalletCall(t, transport.calls[2])
	var proofData []byte
	if err := json.Unmarshal(proof["data"], &proofData); err != nil {
		t.Fatal(err)
	}
	var releaseResult sdk.GetPublicKeyResult
	if err := json.Unmarshal(transport.calls[1].body, new(sdk.GetPublicKeyArgs)); err != nil {
		t.Fatal(err)
	}
	release, err := wallet.GetPublicKey(context.Background(), sdk.GetPublicKeyArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "Show Anvil release signing key")}, anvilrelease.WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	releaseResult = *release
	if want := "anvil release key check\n" + publicKeyHex(releaseResult.PublicKey); string(proofData) != want {
		t.Fatalf("proof data = %q, want %q", proofData, want)
	}
	identityResult, err := wallet.GetPublicKey(context.Background(), sdk.GetPublicKeyArgs{IdentityKey: true}, anvilrelease.WalletOriginator)
	if err != nil {
		t.Fatal(err)
	}
	wantOutput := "wallet identity key: " + publicKeyHex(identityResult.PublicKey) + "\n" +
		"release signing key: " + publicKeyHex(releaseResult.PublicKey) + "\n" +
		"trusted by this binary: false\n"
	if output.String() != wantOutput {
		t.Fatalf("output = %q, want %q", output.String(), wantOutput)
	}
}

func TestReleaseWalletKeyRefusesBadProof(t *testing.T) {
	wallet, other := testProtoWallet(t), testProtoWallet(t)
	transport := &walletCallTransport{t: t}
	transport.respond = func(call walletCall) (*http.Response, error) {
		if call.path == "/getPublicKey" {
			var args sdk.GetPublicKeyArgs
			if err := json.Unmarshal(call.body, &args); err != nil {
				t.Fatal(err)
			}
			result, err := wallet.GetPublicKey(context.Background(), args, anvilrelease.WalletOriginator)
			if err != nil {
				t.Fatal(err)
			}
			return walletResponse(t, http.StatusOK, result), nil
		}
		var args sdk.CreateSignatureArgs
		if err := json.Unmarshal(call.body, &args); err != nil {
			t.Fatal(err)
		}
		result, err := other.CreateSignature(context.Background(), args, anvilrelease.WalletOriginator)
		if err != nil {
			t.Fatal(err)
		}
		return walletResponse(t, http.StatusOK, result), nil
	}
	useWalletTransport(t, transport)
	var output bytes.Buffer
	err := releaseWalletKey(nil, &output)
	if err == nil || !strings.Contains(err.Error(), "proof did not verify") {
		t.Fatalf("releaseWalletKey error = %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("wallet-key printed key lines: %q", output.String())
	}
}

func TestCanonicalWalletTransportLeavesIdentityRequestUntouched(t *testing.T) {
	base := &walletCallTransport{t: t, respond: func(call walletCall) (*http.Response, error) {
		return walletResponse(t, http.StatusOK, map[string]string{}), nil
	}}
	body := []byte(`{"identityKey":true}`)
	req, err := http.NewRequest(http.MethodPost, defaultWalletURL+"/getPublicKey", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Originator", anvilrelease.WalletOriginator)
	if _, err := (canonicalWalletTransport{base: base}).RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if len(base.calls) != 1 || string(base.calls[0].body) != string(body) {
		t.Fatalf("identity request was changed: %#v", base.calls)
	}
}

func TestReleaseSignWalletRequestFailuresDoNotWriteSignature(t *testing.T) {
	tests := []struct {
		name    string
		respond func(walletCall) (*http.Response, error)
		want    string
	}{
		{"wallet error", func(walletCall) (*http.Response, error) {
			return walletResponse(t, http.StatusBadRequest, "wallet declined"), nil
		}, "refused or failed"},
		{"direct key", func(walletCall) (*http.Response, error) {
			return walletResponse(t, http.StatusBadRequest, "Privileged operations are not available in direct-key mode"), nil
		}, "sign with --key instead"},
		{"transport", func(call walletCall) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: call.path, Err: errors.New("connection refused")}
		}, "not answering"},
		{"redirect", func(walletCall) (*http.Response, error) { return walletResponse(t, http.StatusFound, "redirect"), nil }, "refused or failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := &walletCallTransport{t: t, respond: test.respond}
			useWalletTransport(t, transport)
			dir := t.TempDir()
			checksums := filepath.Join(dir, "checksums.txt")
			if err := os.WriteFile(checksums, []byte("hash  file\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			err := runReleaseCommand([]string{"sign", "--wallet", "--tag", "v3.7.1", checksums}, &output)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("sign error = %v", err)
			}
			if output.Len() != 0 {
				t.Fatalf("sign printed key line: %q", output.String())
			}
			if _, err := os.Stat(checksums + ".sig"); !os.IsNotExist(err) {
				t.Fatalf("signature file exists or stat failed: %v", err)
			}
		})
	}
}

func TestReleaseSignWalletRejectsNonLoopbackAndInvalidKeyFlags(t *testing.T) {
	transport := &walletCallTransport{t: t, respond: func(walletCall) (*http.Response, error) {
		t.Fatal("wallet request should not occur")
		return nil, nil
	}}
	useWalletTransport(t, transport)
	dir := t.TempDir()
	checksums := filepath.Join(dir, "checksums.txt")
	if err := os.WriteFile(checksums, []byte("hash  file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"sign", "--wallet", "--wallet-url", "http://192.0.2.1:3321", "--tag", "v3.7.1", checksums},
		{"sign", "--wallet", "--key", "key.wif", "--tag", "v3.7.1", checksums},
		{"sign", "--tag", "v3.7.1", checksums},
	} {
		if err := runReleaseCommand(args, io.Discard); err == nil {
			t.Fatalf("sign args %q succeeded", args)
		}
		if _, err := os.Stat(checksums + ".sig"); !os.IsNotExist(err) {
			t.Fatalf("sign args %q wrote signature: %v", args, err)
		}
	}
	if len(transport.calls) != 0 {
		t.Fatalf("non-loopback or usage error made %d requests", len(transport.calls))
	}
}
