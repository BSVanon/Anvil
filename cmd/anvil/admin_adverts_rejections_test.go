package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestAdvertRevokeRejectsInvalidRequestsBeforeFunding(t *testing.T) {
	f := newAdvertAdminFixture(t)
	retiredKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	retired, _ := f.advertiser(t, retiredKey, advertOldDomain)
	foreign := f.mint(t, retired, overlay.ProtocolSHIP, "tm_retired")
	current := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_own")
	retiredBundle := advertTestBundle(t, retiredKey)
	ownBundle := advertTestBundle(t, f.key)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, test := range []struct {
		name, remote, token string
		payload             any
		status              int
		code                string
	}{
		{"wrong passphrase", "127.0.0.1:1", advertTestToken, map[string]any{"all": true, "identity_bundle": retiredBundle, "passphrase": "incorrect passphrase"}, 422, "ERR_ADVERT_BUNDLE_INVALID"},
		{"foreign outpoint next to owned", "127.0.0.1:1", advertTestToken, map[string]any{"outpoints": []string{current.String(), foreign.String()}}, 404, "ERR_ADVERT_NOT_FOUND"},
		{"off-loopback valid bundle", "198.51.100.42:1", advertTestToken, map[string]any{"all": true, "identity_bundle": retiredBundle, "passphrase": advertPass}, 403, "ERR_ADVERT_BUNDLE_LOOPBACK_ONLY"},
		{"off-loopback malformed secret", "198.51.100.42:1", advertTestToken, map[string]any{"passphrase": 42}, 403, "ERR_ADVERT_BUNDLE_LOOPBACK_ONLY"},
		{"own bundle", "127.0.0.1:1", advertTestToken, map[string]any{"all": true, "identity_bundle": ownBundle, "passphrase": advertPass}, 400, "ERR_ADVERT_INVALID"},
		{"all without bundle", "127.0.0.1:1", advertTestToken, map[string]any{"all": true}, 400, "ERR_ADVERT_INVALID"},
		{"stale excludes current", "198.51.100.42:1", advertTestToken, map[string]any{"stale": true}, 409, "ERR_ADVERT_NOTHING_TO_REVOKE"},
		{"no operator token", "127.0.0.1:1", "", map[string]any{"stale": true}, 401, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.request(t, "POST", "/admin/adverts/revoke", test.remote, test.token, test.payload)
			assertNoAdvertSecret(t, retiredKey, response.Body.Bytes())
			var result struct{ Code string }
			_ = json.Unmarshal(response.Body.Bytes(), &result)
			if response.Code != test.status || result.Code != test.code {
				t.Fatalf("got %d %q, want %d %q", response.Code, result.Code, test.status, test.code)
			}
			if f.wallet.createCalls != 0 || f.wallet.signCalls != 0 {
				t.Fatal("refusal reached the wallet action path")
			}
		})
	}
	assertNoAdvertSecret(t, retiredKey, logs.Bytes())
	f.lookup(t, "ls_ship", `{"topics":["tm_retired"]}`, foreign)
	f.lookup(t, "ls_ship", `{"topics":["tm_own"]}`, current)
}

func TestAdvertRevokeWalletRefusalReturnsFixedCode(t *testing.T) {
	f := newAdvertAdminFixture(t)
	current := f.mint(t, f.adv, overlay.ProtocolSLAP, "ls_own")
	f.wallet.refuse = errors.New("private wallet detail")
	response := f.request(t, "POST", "/admin/adverts/revoke", "127.0.0.1:1", advertTestToken,
		map[string]any{"outpoints": []string{current.String()}})
	if response.Code != http.StatusUnprocessableEntity || !bytes.Contains(response.Body.Bytes(), []byte("ERR_ADVERT_REVOKE_FAILED")) ||
		bytes.Contains(response.Body.Bytes(), []byte(f.wallet.refuse.Error())) || f.wallet.signCalls != 0 {
		t.Fatalf("wallet refusal = %d %s", response.Code, response.Body)
	}
	f.lookup(t, "ls_slap", `{"service":"ls_own"}`, current)
}
