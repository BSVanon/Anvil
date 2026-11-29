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

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
)

const defaultWalletURL = "http://127.0.0.1:3321"

var walletHTTPTransport http.RoundTripper = http.DefaultTransport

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
	reason := "Sign Anvil release " + tag
	if len(reason) > 50 {
		return errors.New("wallet privileged reason is too long")
	}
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
		return nil, errors.New("--wallet-url must be an http or https loopback URL")
	}
	client := &http.Client{Timeout: 10 * time.Minute, Transport: canonicalWalletTransport{base: walletHTTPTransport}, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return substrates.NewHTTPWalletJSON(anvilrelease.WalletOriginator, strings.TrimRight(rawURL, "/"), client), nil
}

// canonicalWalletTransport corrects value-typed SDK JSON fields because go-sdk v1.7.8 wallet/encoding_json.go:29,62 uses pointer-receiver MarshalJSON.
type canonicalWalletTransport struct{ base http.RoundTripper }

func (t canonicalWalletTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && (req.URL.Path == "/getPublicKey" || req.URL.Path == "/createSignature") {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, err
		}
		var identityKey bool
		if raw, ok := fields["identityKey"]; ok {
			if err := json.Unmarshal(raw, &identityKey); err != nil {
				return nil, err
			}
		}
		if identityKey {
			delete(fields, "protocolID")
			delete(fields, "keyID")
			delete(fields, "counterparty")
			delete(fields, "privileged")
			delete(fields, "privilegedReason")
			body, err = json.Marshal(fields)
			if err != nil {
				return nil, err
			}
		} else if _, ok := fields["protocolID"]; ok {
			fields["protocolID"] = json.RawMessage(`[2,"anvil release signing"]`)
			fields["counterparty"] = json.RawMessage(`"self"`)
			body, err = json.Marshal(fields)
			if err != nil {
				return nil, err
			}
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func walletHostAllowed(host string) bool {
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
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
		return fmt.Errorf("wallet at %s refused or failed the request: %s\nthis wallet login has no password-protected key, so sign with --key instead", walletURL, message)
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
