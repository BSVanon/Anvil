package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestAdvertRevokeBundleRequiresDirectLoopback(t *testing.T) {
	f := newAdvertAdminFixture(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	raw := advertTestBundle(t, key)
	retired, _ := f.advertiser(t, key, advertOldDomain)
	f.mint(t, retired, overlay.ProtocolSHIP, "tm_example")
	bundle, err := json.Marshal(map[string]any{"all": true, "identity_bundle": raw, "passphrase": advertPass, "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	trusted := f.newServer(t, f.ops, true)
	for _, tc := range []struct {
		name, addr, body string
		headers          map[string]string
		trustProxy       bool
		want             int
	}{
		{"nginx", "127.0.0.1:1234", string(bundle), map[string]string{"X-Forwarded-For": "198.51.100.2", "X-Real-IP": "198.51.100.2"}, false, 403},
		{"forwarded", "[::1]:1234", `{"all":true,"pass\u0070hrase":`, map[string]string{"Forwarded": "for=198.51.100.2"}, false, 403},
		{"forwarded host", "127.0.0.1:1234", string(bundle), map[string]string{"X-Forwarded-Host": ""}, false, 403},
		{"real ip", "127.0.0.1:1234", string(bundle), map[string]string{"X-Real-IP": ""}, false, 403},
		{"trusted proxy mode", "127.0.0.1:1234", string(bundle), nil, true, 403},
		{"IPv6 direct", "[::1]:1234", string(bundle), nil, false, 200},
		{"IPv4 direct", "127.0.0.1:1234", string(bundle), nil, false, 200},
		{"remote without fields", "198.51.100.2:1234", `{"stale":true,"dry_run":true}`, map[string]string{"Forwarded": "for=198.51.100.2"}, false, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := f.server
			if tc.trustProxy {
				srv = trusted
			}
			r := httptest.NewRequest("POST", advertRevokePath, strings.NewReader(tc.body))
			r.RemoteAddr = tc.addr
			r.Header.Set("Authorization", "Bearer "+advertTestToken)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
			if w.Code != tc.want || tc.want == 403 && !strings.Contains(w.Body.String(), "ERR_ADVERT_BUNDLE_LOOPBACK_ONLY") {
				t.Fatalf("revoke status = %d %s, want %d", w.Code, w.Body, tc.want)
			}
		})
	}
	if f.wallet.createCalls != 0 {
		t.Fatal("preview reached funding")
	}
}

func TestAdvertRevokeDryRunRequiresBoolean(t *testing.T) {
	f := newAdvertAdminFixture(t)
	minted := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	for _, invalid := range []any{nil, "true", 1, []bool{true}, map[string]bool{"value": true}} {
		reply := f.request(t, "POST", advertRevokePath, "127.0.0.1:1", advertTestToken,
			map[string]any{"outpoints": []string{minted.String()}, "dry_run": invalid})
		if reply.Code != 400 || !strings.Contains(reply.Body.String(), "ERR_ADVERT_INVALID") || f.wallet.createCalls != 0 {
			t.Fatalf("dry_run %v returned %d %s (funded %d)", invalid, reply.Code, reply.Body, f.wallet.createCalls)
		}
	}
	req := httptest.NewRequest("POST", advertRevokePath, strings.NewReader(fmt.Sprintf(
		`{"outpoints":[%q],"dry_run":null,"dry_run":false}`, minted.String())))
	req.Header.Set("Authorization", "Bearer "+advertTestToken)
	reply := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(reply, req)
	if reply.Code != 400 || !strings.Contains(reply.Body.String(), "ERR_ADVERT_INVALID") || f.wallet.createCalls != 0 {
		t.Fatalf("duplicate dry_run returned %d %s (funded %d)", reply.Code, reply.Body, f.wallet.createCalls)
	}
}

func TestAdvertRevokeCurrentURLEquivalence(t *testing.T) {
	for _, domain := range []string{"https://NEW.example", "https://new.example/", "https://new.example:443/"} {
		t.Run(domain, func(t *testing.T) {
			f := newAdvertAdminFixture(t)
			f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
			f.adv.HostingURL = domain
			rows := f.request(t, "GET", "/admin/adverts", "127.0.0.1:1", advertTestToken, nil)
			var result []federation.OwnedAdvertisement
			if rows.Code != 200 || json.Unmarshal(rows.Body.Bytes(), &result) != nil || len(result) != 1 ||
				result[0].State != federation.AdvertisementCurrent {
				t.Fatalf("listing for equivalent URL = %d %s", rows.Code, rows.Body)
			}
			assertStaleAdvertSelectionEmpty(t, f)
		})
	}
	f := newAdvertAdminFixture(t)
	f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	f.adv.HostingURL = ""
	assertStaleAdvertSelectionEmpty(t, f)
}

func assertStaleAdvertSelectionEmpty(t *testing.T, f *advertAdminFixture) {
	t.Helper()
	reply := f.request(t, "POST", advertRevokePath, "127.0.0.1:1", advertTestToken, api.AdvertRevokeSelection{Stale: true})
	if reply.Code != 409 || !strings.Contains(reply.Body.String(), "ERR_ADVERT_NOTHING_TO_REVOKE") || f.wallet.createCalls != 0 {
		t.Fatalf("stale selection at %q returned %d %s (funded %d)", f.adv.HostingURL, reply.Code, reply.Body, f.wallet.createCalls)
	}
}
