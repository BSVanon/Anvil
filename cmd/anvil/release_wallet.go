package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/BSVanon/Anvil/internal/netguard"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
)

const defaultWalletURL = "http://127.0.0.1:3321"

// walletHTTPTransport is the transport the release-wallet client sends on.
// Nil means a netguard loopback transport: the wallet is on this host.
var walletHTTPTransport http.RoundTripper

var releaseTrustedKeys = anvilrelease.TrustedKeys

func releaseSignWallet(walletURL, tag string, checksums []byte, outPath string, force bool, out io.Writer) error {
	wallet, err := newReleaseWallet(walletURL)
	if err != nil {
		return err
	}
	ctx := context.Background()
	pubResult, err := wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "Show Anvil release signing key")})
	if err != nil {
		return walletRequestError(walletURL, err)
	}
	pub, err := walletPublicKey(pubResult)
	if err != nil {
		return err
	}
	keys, err := releaseTrustedKeys()
	if err != nil {
		return err
	}
	if !trustedReleaseKey(pub, keys) {
		return fmt.Errorf("wallet release signing key %s is not trusted by this binary", publicKeyHex(pub))
	}
	reason := walletSignReason(tag, checksums)
	if len(reason) > 50 {
		return errors.New("wallet privileged reason is too long")
	}
	fmt.Fprintf(out, "approve only a request from anvil-release with reason: %s\n", reason)
	result, err := wallet.CreateSignature(ctx, sdk.CreateSignatureArgs{
		EncryptionArgs: anvilrelease.WalletParameters(true, reason), Data: anvilrelease.Message(tag, checksums),
	})
	if err != nil {
		return walletRequestError(walletURL, err)
	}
	if result == nil || result.Signature == nil {
		return errors.New("wallet returned no signature")
	}
	sig, err := anvilrelease.Encode(pub, result.Signature)
	if err != nil {
		return fmt.Errorf("wallet returned an invalid signature: %w", err)
	}
	if _, err := anvilrelease.VerifyWithKeys(tag, checksums, sig, keys); err != nil {
		return fmt.Errorf("wallet signature did not verify: %w", err)
	}
	if err := writeSignatureFile(outPath, anvilrelease.FormatSigFile(sig), force); err != nil {
		return err
	}
	fmt.Fprintln(out, publicKeyHex(pub))
	return nil
}

func walletSignReason(tag string, checksums []byte) string {
	digest := sha256.Sum256(anvilrelease.Message(tag, checksums))
	return fmt.Sprintf("Sign Anvil %s checksums %x", tag, digest[:6])
}

func releaseWalletKey(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("release wallet-key", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	walletURL := fs.String("wallet-url", defaultWalletURL, "release wallet URL")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return errors.New("usage: anvil release wallet-key [--wallet-url URL]")
	}
	wallet, err := newReleaseWallet(*walletURL)
	if err != nil {
		return err
	}
	ctx := context.Background()
	fmt.Fprintln(out, `approve only requests from anvil-release for protocol "anvil release signing"`)
	identity, err := wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true})
	if err != nil {
		return walletRequestError(*walletURL, err)
	}
	identityKey, err := walletPublicKey(identity)
	if err != nil {
		return err
	}
	releaseResult, err := wallet.GetPublicKey(ctx, sdk.GetPublicKeyArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "Show Anvil release signing key")})
	if err != nil {
		return walletRequestError(*walletURL, err)
	}
	releaseKey, err := walletPublicKey(releaseResult)
	if err != nil {
		return err
	}
	proof := []byte("anvil release key check\n" + publicKeyHex(releaseKey))
	proofResult, err := wallet.CreateSignature(ctx, sdk.CreateSignatureArgs{EncryptionArgs: anvilrelease.WalletParameters(true, "Show Anvil release signing key"), Data: proof})
	if err != nil {
		return walletRequestError(*walletURL, err)
	}
	if proofResult == nil || proofResult.Signature == nil {
		return errors.New("wallet returned no proof signature")
	}
	digest := sha256.Sum256(proof)
	if !proofResult.Signature.Verify(digest[:], releaseKey) {
		return errors.New("wallet release signing key proof did not verify")
	}
	keys, err := releaseTrustedKeys()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "wallet identity key: %s\n", publicKeyHex(identityKey))
	fmt.Fprintf(out, "release signing key: %s\n", publicKeyHex(releaseKey))
	fmt.Fprintf(out, "trusted by this binary: %t\n", trustedReleaseKey(releaseKey, keys))
	return nil
}

func newReleaseWallet(rawURL string) (*substrates.HTTPWalletJSON, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !walletHostAllowed(parsed.Hostname()) {
		return nil, errors.New("--wallet-url must be an http or https URL with host 127.0.0.1 or [::1]")
	}
	base := walletHTTPTransport
	if base == nil {
		// A signature waits on the person approving it, so no header timeout.
		base = netguard.LoopbackTransport(netguard.Options{ResponseHeaderTimeout: -1})
	}
	client := &http.Client{Timeout: 10 * time.Minute, Transport: canonicalWalletTransport{base: base}, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return substrates.NewHTTPWalletJSON(anvilrelease.WalletOriginator, strings.TrimRight(rawURL, "/"), client), nil
}

const maxWalletResponseBytes = 64 * 1024

var errWalletResponseTooLarge = errors.New("wallet response too large")

// canonicalWalletTransport restricts requests to the fixed release-wallet API.
type canonicalWalletTransport struct{ base http.RoundTripper }

func (t canonicalWalletTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || (req.URL.Path != "/getPublicKey" && req.URL.Path != "/createSignature") {
		return nil, errors.New("wallet request is not a permitted release-wallet request")
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	canonical, err := canonicalWalletBody(req.URL.Path, body)
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(canonical))
	req.ContentLength = int64(len(canonical))
	base := t.base
	if base == nil {
		base = netguard.LoopbackTransport(netguard.Options{ResponseHeaderTimeout: -1})
	}
	response, err := base.RoundTrip(req)
	if err != nil || response == nil || response.Body == nil {
		return response, err
	}
	response.Body = &walletResponseBody{ReadCloser: response.Body}
	if response.StatusCode != http.StatusOK {
		// go-sdk ignores body read errors on error replies, so read the
		// bounded body here and report an oversize reply as such.
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			return nil, err
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
	}
	return response, nil
}

func walletHostAllowed(host string) bool {
	return host == "127.0.0.1" || host == "::1"
}

func canonicalWalletBody(path string, body []byte) ([]byte, error) {
	duplicate, err := duplicateJSONMember(body)
	if err != nil {
		return nil, errors.New("wallet request has invalid JSON")
	}
	if duplicate {
		return nil, errors.New("wallet request has a duplicate JSON member")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, errors.New("wallet request has invalid JSON")
	}
	if path == "/getPublicKey" {
		if len(fields) == 1 && jsonFieldEquals(fields, "identityKey", true) {
			return []byte(`{"identityKey":true}`), nil
		}
		if identityWalletRequest(fields) {
			return []byte(`{"identityKey":true}`), nil
		}
		if _, ok := fields["identityKey"]; ok {
			return nil, errors.New("wallet identity request has contradictory fields")
		}
		if len(fields) != 5 {
			return nil, errors.New("wallet request has an unexpected shape")
		}
		return canonicalReleaseWalletBody(fields, nil)
	}
	if len(fields) != 6 {
		return nil, errors.New("wallet signature request has an unexpected shape")
	}
	data, ok := fields["data"]
	if !ok || !nonEmptyJSONByteArray(data) {
		return nil, errors.New("wallet signature request has no data")
	}
	return canonicalReleaseWalletBody(fields, data)
}

func canonicalReleaseWalletBody(fields map[string]json.RawMessage, data json.RawMessage) ([]byte, error) {
	var reason string
	if !releaseWalletProtocol(fields["protocolID"]) || !jsonFieldEquals(fields, "keyID", "1") || !releaseWalletCounterparty(fields["counterparty"]) ||
		!jsonFieldEquals(fields, "privileged", true) || !jsonFieldString(fields, "privilegedReason", &reason) ||
		reason == "" || len(reason) > 50 {
		return nil, errors.New("wallet request does not use fixed release parameters")
	}
	if data == nil {
		return json.Marshal(struct {
			ProtocolID       [2]any `json:"protocolID"`
			KeyID            string `json:"keyID"`
			Counterparty     string `json:"counterparty"`
			Privileged       bool   `json:"privileged"`
			PrivilegedReason string `json:"privilegedReason"`
		}{[2]any{float64(2), "anvil release signing"}, "1", "self", true, reason})
	}
	return json.Marshal(struct {
		ProtocolID       [2]any          `json:"protocolID"`
		KeyID            string          `json:"keyID"`
		Counterparty     string          `json:"counterparty"`
		Privileged       bool            `json:"privileged"`
		PrivilegedReason string          `json:"privilegedReason"`
		Data             json.RawMessage `json:"data"`
	}{[2]any{float64(2), "anvil release signing"}, "1", "self", true, reason, data})
}

func identityWalletRequest(fields map[string]json.RawMessage) bool {
	return len(fields) == 3 && jsonFieldEquals(fields, "identityKey", true) &&
		emptyWalletProtocol(fields["protocolID"]) && emptyWalletCounterparty(fields["counterparty"])
}

func releaseWalletProtocol(raw json.RawMessage) bool {
	return string(raw) == `[2,"anvil release signing"]` ||
		string(raw) == `{"SecurityLevel":2,"Protocol":"anvil release signing"}`
}

func emptyWalletProtocol(raw json.RawMessage) bool {
	return string(raw) == `[0,""]` || string(raw) == `{"SecurityLevel":0,"Protocol":""}`
}

func releaseWalletCounterparty(raw json.RawMessage) bool {
	return string(raw) == `"self"` || string(raw) == `{"Type":2,"Counterparty":null}`
}

func emptyWalletCounterparty(raw json.RawMessage) bool {
	return string(raw) == `null` || string(raw) == `{"Type":0,"Counterparty":null}`
}

func jsonFieldEquals(fields map[string]json.RawMessage, name string, want any) bool {
	raw, ok := fields[name]
	if !ok {
		return false
	}
	var got any
	return json.Unmarshal(raw, &got) == nil && fmt.Sprintf("%#v", got) == fmt.Sprintf("%#v", want)
}

func jsonFieldString(fields map[string]json.RawMessage, name string, value *string) bool {
	raw, ok := fields[name]
	return ok && json.Unmarshal(raw, value) == nil
}

func nonEmptyJSONByteArray(raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var bytes []uint8
	return json.Unmarshal(raw, &bytes) == nil && len(bytes) > 0
}

type walletResponseBody struct {
	io.ReadCloser
	read int
}

func (b *walletResponseBody) Read(p []byte) (int, error) {
	if b.read > maxWalletResponseBytes {
		return 0, errWalletResponseTooLarge
	}
	remaining := maxWalletResponseBytes + 1 - b.read
	if len(p) > remaining {
		p = p[:remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.read += n
	if b.read > maxWalletResponseBytes {
		return n, errWalletResponseTooLarge
	}
	return n, err
}

func walletPublicKey(result *sdk.GetPublicKeyResult) (*ec.PublicKey, error) {
	if result == nil || result.PublicKey == nil || len(result.PublicKey.Compressed()) != 33 {
		return nil, errors.New("wallet returned no valid public key")
	}
	return result.PublicKey, nil
}

func trustedReleaseKey(key *ec.PublicKey, keys []*ec.PublicKey) bool {
	for _, trusted := range keys {
		if trusted != nil && string(trusted.Compressed()) == string(key.Compressed()) {
			return true
		}
	}
	return false
}

func walletRequestError(walletURL string, err error) error {
	message := sanitizeWalletError(err.Error())
	var urlError *url.Error
	var networkError net.Error
	if errors.As(err, &urlError) || errors.As(err, &networkError) {
		return fmt.Errorf("wallet is not answering at %s and must be open and logged in: %s", walletURL, message)
	}
	if strings.Contains(strings.ToLower(message), "direct-key mode") {
		return fmt.Errorf("wallet at %s refused or failed the request: %s\nthis wallet cannot make privileged signatures (it is a single-key wallet, for example one restored from a private key); use a 12-word recovery-phrase wallet, or sign with --key instead", walletURL, message)
	}
	return fmt.Errorf("wallet at %s refused or failed the request: %s", walletURL, message)
}

func sanitizeWalletError(message string) string {
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != ' ' {
			return -1
		}
		return r
	}, message)
	if len(message) > 200 {
		return message[:200]
	}
	return message
}
