package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type brc31SerializationVector struct {
	Name, Method, Target, Body, Nonce, Signature string
	Headers                                      map[string]string
	RequestID, Preimage                          []byte
}

type brc31SerializationFixture struct {
	Version, SenderIdentity, ServerIdentity, YourNonce string
	Vectors, BindingVectors                            []brc31SerializationVector
}

func loadBRC31Serialization(t *testing.T) brc31SerializationFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/brc31-serialization.json")
	require.NoError(t, err)
	var fixture brc31SerializationFixture
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Equal(t, "4.1.1", fixture.Version)
	require.Len(t, fixture.Vectors, 13)
	require.Len(t, fixture.BindingVectors, 3)
	return fixture
}

type serializationTestWallet struct {
	wallet.Interface
	attempts [][]byte
}

func (w *serializationTestWallet) VerifySignature(ctx context.Context, args wallet.VerifySignatureArgs, originator string) (*wallet.VerifySignatureResult, error) {
	w.attempts = append(w.attempts, bytes.Clone(args.Data))
	return w.Interface.VerifySignature(ctx, args, originator)
}

func serializationKey(t *testing.T, scalar byte, want string) (*ec.PublicKey, wallet.Interface) {
	t.Helper()
	priv, pub := ec.PrivateKeyFromBytes([]byte{scalar})
	require.Equal(t, want, pub.ToDERHex())
	w, err := wallet.NewCompletedProtoWallet(priv)
	require.NoError(t, err)
	return pub, w
}

func (f brc31SerializationFixture) request(v brc31SerializationVector) *http.Request {
	r := httptest.NewRequest(v.Method, v.Target, strings.NewReader(v.Body))
	for k, value := range v.Headers {
		r.Header.Set(k, value)
	}
	r.Header.Set(brc104.HeaderVersion, auth.AUTH_VERSION)
	r.Header.Set(brc104.HeaderMessageType, string(auth.MessageTypeGeneral))
	r.Header.Set(brc104.HeaderIdentityKey, f.SenderIdentity)
	r.Header.Set(brc104.HeaderRequestID, base64.StdEncoding.EncodeToString(v.RequestID))
	r.Header.Set(brc104.HeaderYourNonce, f.YourNonce)
	r.Header.Set(brc104.HeaderNonce, v.Nonce)
	r.Header.Set(brc104.HeaderSignature, v.Signature)
	return r
}

func (f brc31SerializationFixture) legacy(t *testing.T, v brc31SerializationVector) brc31SerializationVector {
	t.Helper()
	_, sender := serializationKey(t, 1, f.SenderIdentity)
	server, err := ec.PublicKeyFromString(f.ServerIdentity)
	require.NoError(t, err)
	v.Preimage, err = authpayload.FromHTTPRequest(v.RequestID, f.request(v))
	require.NoError(t, err)
	result, err := sender.CreateSignature(t.Context(), wallet.CreateSignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: auth.AUTH_PROTOCOL_ID},
			KeyID:        v.Nonce + " " + f.YourNonce,
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: server},
		},
		Data: v.Preimage,
	}, "")
	require.NoError(t, err)
	v.Signature = hex.EncodeToString(result.Signature.Serialize())
	return v
}

func (f brc31SerializationFixture) server(t *testing.T) (*Server, *serializationTestWallet) {
	t.Helper()
	_, serverWallet := serializationKey(t, 2, f.ServerIdentity)
	observer := &serializationTestWallet{Interface: serverWallet}
	rootSites := filepath.Join(t.TempDir(), "sites.conf")
	require.NoError(t, os.WriteFile(rootSites, []byte("domain example.org\n"), 0600))
	settings, _, _ := newAdminSettingsStore(t, nil, "", fmt.Sprintf(`[mesh]
allowed_peers = [%q]
seeds = ["wss://peer.example/mesh"]
[overlay]
named_peers = ["https://peer.example"]
[bsv]
header_fallback_peers = ["https://peer.example"]
`, f.ServerIdentity))
	srv := NewServer(ServerConfig{
		Wallet: observer, IdentityPub: f.ServerIdentity, MessageboxRateBurst: 1000,
		Admin: AdminConfig{OperatorKeys: []string{f.SenderIdentity}, Mode: "gateway", Settings: settings,
			RootSitesFile: rootSites, SiteDNSLookup: stubSiteDNS{
				ip:  func(context.Context, string) ([]net.IPAddr, error) { return nil, nil },
				txt: func(context.Context, string) ([]string, error) { return nil, nil },
			}},
	})
	t.Cleanup(srv.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = fmt.Fprintf(w, "%s %s %s\n%s", r.Header.Get(sidecar.HeaderIdentityKey), r.Method, r.URL.RequestURI(), body)
	}))
	t.Cleanup(upstream.Close)
	registry := sidecar.New(t.TempDir(), nil)
	entry := sidecar.DefaultEntry("x", upstream.URL)
	entry.Auth = "brc31"
	entry.Methods = []string{http.MethodGet, http.MethodPost, http.MethodPut}
	require.NoError(t, registry.Add(entry))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		registry.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return registry.Healthy("x") }, 3*time.Second, 5*time.Millisecond)
	srv.SetSidecars(registry)
	return srv, observer
}

func (f brc31SerializationFixture) seedSession(t *testing.T, srv *Server) {
	t.Helper()
	sender, _ := serializationKey(t, 1, f.SenderIdentity)
	require.NoError(t, srv.brc31Sessions.AddSession(&auth.PeerSession{
		IsAuthenticated: true, PeerIdentityKey: sender, SessionNonce: f.YourNonce,
		PeerNonce: base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}))
}

func TestBRC31SerializationRoutes(t *testing.T) {
	f := loadBRC31Serialization(t)
	srv, observer := f.server(t)
	handler := srv.Handler()
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			f.seedSession(t, srv)
			rec := httptest.NewRecorder()
			observer.attempts = nil
			handler.ServeHTTP(rec, f.request(v))
			wantAttempts := 1
			switch v.Name {
			case "space", "ipv6-delete", "ipv6-dns":
				assertSerializationRefused(t, rec)
				require.Len(t, observer.attempts, 1)
				v = f.legacy(t, v)
				rec = httptest.NewRecorder()
				observer.attempts = nil
				handler.ServeHTTP(rec, f.request(v))
			case "header-order", "peer-delete", "space-ordered", "ipv6-delete-ordered", "ipv6-dns-ordered":
				wantAttempts = 2
			case "multipart-ordered":
				wantAttempts = 3
			case "multipart-stripped":
				assertSerializationRefused(t, rec)
				require.Len(t, observer.attempts, 3)
				for _, attempt := range observer.attempts {
					require.NotEqual(t, v.Preimage, attempt)
				}
				return
			}
			require.Len(t, observer.attempts, wantAttempts, rec.Body.String())
			require.Equal(t, v.Preimage, observer.attempts[wantAttempts-1])
			require.NotEmpty(t, rec.Header().Get(brc104.HeaderSignature))
			srv.brc31Sessions.mu.Lock()
			session := srv.brc31Sessions.sessions[f.YourNonce]
			proven, identity := session.proven, session.identity
			srv.brc31Sessions.mu.Unlock()
			require.True(t, proven)
			require.Equal(t, f.SenderIdentity, identity)
			assertSerializationRoute(t, f, v, rec)
		})
	}
}

func assertSerializationRoute(t *testing.T, f brc31SerializationFixture, v brc31SerializationVector, rec *httptest.ResponseRecorder) {
	t.Helper()
	status := http.StatusOK
	var body string
	switch v.Name {
	case "dns":
		body = `"domain":"example.org"`
	case "peer-delete":
		body = `"applies":"restart"`
		require.NotContains(t, rec.Body.String(), f.ServerIdentity)
	case "ipv6-delete", "ipv6-delete-ordered":
		status, body = http.StatusBadRequest, "invalid site entry"
	case "ipv6-dns", "ipv6-dns-ordered":
		status, body = http.StatusBadRequest, `"code":"site_not_domain"`
	default:
		body = fmt.Sprintf("%s %s %s\n%s", f.SenderIdentity, v.Method, strings.TrimPrefix(v.Target, "/svc/x"), v.Body)
		require.Equal(t, body, rec.Body.String())
	}
	require.Equal(t, status, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), body)
}

func assertSerializationRefused(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"status":"error","code":"ERR_AUTH_FAILED","description":"Invalid signature"}`, rec.Body.String())
	require.Empty(t, rec.Header().Get(brc104.HeaderSignature))
}

func TestBRC31SerializationTampering(t *testing.T) {
	f := loadBRC31Serialization(t)
	srv, observer := f.server(t)
	f.seedSession(t, srv)
	handler := srv.Handler()
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			mutations := map[string]func(*http.Request){
				"method": func(r *http.Request) { r.Method = http.MethodPut },
				"decoded-path": func(r *http.Request) {
					r.URL.Path += "-tampered"
					r.URL.RawPath = ""
				},
				"escaped-path": func(r *http.Request) {
					escaped := r.URL.EscapedPath() + "%21"
					r.URL.Path, _ = url.PathUnescape(escaped)
					r.URL.RawPath = escaped
				},
				"query": func(r *http.Request) { r.URL.RawQuery += "&tampered=1" },
				"body": func(r *http.Request) {
					const replacement = "tampered bytes"
					r.Body = io.NopCloser(strings.NewReader(replacement))
					r.ContentLength = int64(len(replacement))
				},
			}
			for name := range v.Headers {
				mutations["header-"+name] = func(r *http.Request) { r.Header.Set(name, "tampered") }
			}
			for _, variant := range []struct {
				name   string
				signed brc31SerializationVector
			}{{"sdk", v}, {"legacy", f.legacy(t, v)}} {
				checks := mutations
				if variant.name == "sdk" {
					checks = maps.Clone(mutations)
					switch v.Name {
					case "header-order", "peer-delete", "space-ordered", "ipv6-delete-ordered", "ipv6-dns-ordered", "multipart-ordered", "multipart-stripped":
						checks["escaped-spelling"] = func(r *http.Request) {
							path := r.URL.EscapedPath()
							last := len(path) - 1
							r.URL.RawPath = fmt.Sprintf("%s%%%02X", path[:last], path[last])
						}
					}
					if v.Name == "multipart-ordered" || v.Name == "multipart-stripped" {
						checks["multipart-boundary"] = func(r *http.Request) {
							r.Header.Set("Content-Type", "multipart/form-data; boundary=tampered")
						}
					}
					if v.Name == "multipart-stripped" {
						checks["multipart-no-boundary"] = func(r *http.Request) {
							r.Header.Set("Content-Type", "multipart/form-data")
						}
					}
				}
				for name, mutate := range checks {
					t.Run(variant.name+"/"+name, func(t *testing.T) {
						r := f.request(variant.signed)
						mutate(r)
						observer.attempts = nil
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, r)
						assertSerializationRefused(t, rec)
						require.NotEmpty(t, observer.attempts)
						require.LessOrEqual(t, len(observer.attempts), 4)
						distinct := make(map[string]bool)
						for _, attempt := range observer.attempts {
							require.False(t, distinct[string(attempt)], "duplicate verification")
							distinct[string(attempt)] = true
						}
					})
				}
			}
		})
	}
}

func TestBRC31SDKOrderBindings(t *testing.T) {
	f := loadBRC31Serialization(t)
	vectors := make(map[string]brc31SerializationVector, len(f.BindingVectors))
	for _, v := range f.BindingVectors {
		vectors[v.Name] = v
	}
	srv, observer := f.server(t)
	var handled bool
	// Enter the auth handler directly, before an HTTP parser or proxy can
	// reject the header names that BHTTP can pass to the middleware.
	handler := brc31FixedAuthFailure(srv.brc31PaidAuth, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handled = true
		_, err := io.Copy(w, r.Body)
		require.NoError(t, err)
	}))
	for _, tc := range []struct {
		name, vector, body, contentType string
		legacy, accepted                bool
		attempts                        int
	}{
		{name: "object-signed-empty-received", vector: "json-object", attempts: 1},
		{name: "empty-signed-object-received", vector: "json-empty", body: "{}", attempts: 2},
		{name: "empty-json-skips-sdk-order", vector: "json-empty", attempts: 1},
		{name: "whitespace-before-semicolon", vector: "json-object", body: "{}", contentType: "application/json ; charset=utf-8", attempts: 2},
		{name: "literal-object", vector: "json-object", body: "{}", contentType: "application/json; charset=utf-8", accepted: true, attempts: 2},
		{name: "legacy-empty-json", vector: "json-empty", legacy: true, accepted: true, attempts: 1},
		{name: "out-of-alphabet", vector: "out-of-alphabet", attempts: 1},
		{name: "legacy-out-of-alphabet", vector: "out-of-alphabet", legacy: true, accepted: true, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ok := vectors[tc.vector]
			require.True(t, ok)
			if tc.legacy {
				v = f.legacy(t, v)
			}
			v.Body = tc.body
			r := f.request(v)
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			f.seedSession(t, srv)
			observer.attempts = nil
			handled = false
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			require.Len(t, observer.attempts, tc.attempts, rec.Body.String())
			require.Equal(t, tc.accepted, handled)
			if !tc.accepted {
				assertSerializationRefused(t, rec)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.body, rec.Body.String())
			require.NotEmpty(t, rec.Header().Get(brc104.HeaderSignature))
			require.Equal(t, v.Preimage, observer.attempts[tc.attempts-1])
		})
	}
}
