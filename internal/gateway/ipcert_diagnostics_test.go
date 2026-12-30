package gateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

func TestIPCertRenewalStateReasons(t *testing.T) {
	for _, tc := range []struct{ name, state, reason string }{
		{"null", "null", "missing IP certificate state map"},
		{"malformed", "{private-marker", "invalid IP certificate state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV6.String()},
				Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			if err := os.MkdirAll(ipCertDir(cfg.DataDir), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ipCertDir(cfg.DataDir), "state.json"), []byte(tc.state), 0600); err != nil {
				t.Fatal(err)
			}
			fake := &fakeIPACME{clock: newFakeIPClock()}
			m := fakeIPManager(t, cfg, fake)
			startFakeIPManager(t, m)
			m.Wait()
			requireIPCertReason(t, &logs, "could not read IP certificate renewal state", tc.reason)
		})
	}
}

func TestIPCertIssuanceReasons(t *testing.T) {
	for _, tc := range []struct{ stage, reason string }{
		{"terms", "gateway.acme_accept_tos must be true for IP certificate issuance"},
		{"load account", "load IP ACME account"},
		{"bad key PEM", "invalid IP ACME account key PEM"},
		{"bad key curve", "invalid IP ACME P-256 account key"},
		{"register", "register IP ACME account"},
		{"order", "authorize IP ACME order"},
		{"read", "read IP ACME authorization"},
		{"mismatch", "IP ACME authorization does not match the order"},
		{"no challenge", "IP ACME authorization offers no HTTP-01 challenge"},
		{"prepare", "prepare IP HTTP-01 challenge"},
		{"accept", "accept IP HTTP-01 challenge"},
		{"authorize", "wait for IP HTTP-01 authorization"},
		{"ready", "wait for IP ACME order"},
		{"finalize", "finalize IP ACME order"},
		{"empty chain", "IP ACME order returned an empty certificate chain"},
		{"invalid DER", "parse IP ACME leaf certificate"},
		{"wrong SAN", "IP ACME leaf certificate SAN mismatch"},
		{"extra SAN", "IP ACME leaf certificate SAN mismatch"},
		{"validity", "IP ACME order returned a certificate outside its validity period"},
		{"wrong key", "IP ACME certificate public key does not match CSR"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := IPCertConfig{DataDir: t.TempDir(), IPs: []string{ipCertTestV6.String()},
				AcceptTOS: tc.stage != "terms", Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			fake := &fakeIPACME{clock: newFakeIPClock()}
			client := diagnosticIPACME{fake, tc.stage}
			m := fakeIPManager(t, cfg, fake)
			m.client = func(*ecdsa.PrivateKey) ipACMEClient { return client }
			seedDiagnosticAccountKey(t, m.store.dir, tc.stage)
			cancel := startFakeIPManager(t, m)
			awaitIPTest(t, fake.clock.waits)
			cancel()
			m.Wait()
			requireIPCertReason(t, &logs, "IP certificate issuance failed", tc.reason)
		})
	}
}

func seedDiagnosticAccountKey(t *testing.T, dir, stage string) {
	t.Helper()
	path := filepath.Join(dir, "account.key")
	switch stage {
	case "load account":
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	case "bad key PEM":
		if err := os.WriteFile(path, []byte("private-marker"), 0600); err != nil {
			t.Fatal(err)
		}
	case "bad key curve":
		key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pem, err := ipKeyPEM(key)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, pem, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func requireIPCertReason(t *testing.T, logs *bytes.Buffer, message, reason string) {
	t.Helper()
	got := logs.String()
	if !strings.Contains(got, `"msg":"`+message+`"`) || !strings.Contains(got, `"reason":"`+reason+`"`) ||
		strings.Contains(got, "private-marker") || strings.Contains(got, ipCertTestV6.String()) ||
		strings.Contains(got, ipCertTestV4.String()) {
		t.Fatalf("log = %q, want message %q and fixed reason %q", got, message, reason)
	}
}

type diagnosticIPACME struct {
	*fakeIPACME
	stage string
}

var errPrivateACME = errors.New("private-marker")

func (f diagnosticIPACME) Register(ctx context.Context, account *acme.Account, prompt func(string) bool) (*acme.Account, error) {
	if f.stage == "register" {
		return nil, errPrivateACME
	}
	return f.fakeIPACME.Register(ctx, account, prompt)
}

func (f diagnosticIPACME) AuthorizeOrder(ctx context.Context, ids []acme.AuthzID, opts ...acme.OrderOption) (*acme.Order, error) {
	if f.stage == "order" {
		return nil, errPrivateACME
	}
	return f.fakeIPACME.AuthorizeOrder(ctx, ids, opts...)
}

func (f diagnosticIPACME) GetAuthorization(ctx context.Context, ip string) (*acme.Authorization, error) {
	auth, err := f.fakeIPACME.GetAuthorization(ctx, ip)
	switch f.stage {
	case "read":
		return nil, errPrivateACME
	case "mismatch":
		auth.Identifier.Value = "private-marker"
	case "no challenge":
		auth.Challenges = nil
	}
	return auth, err
}

func (f diagnosticIPACME) HTTP01ChallengeResponse(token string) (string, error) {
	if f.stage == "prepare" {
		return "", errPrivateACME
	}
	return f.fakeIPACME.HTTP01ChallengeResponse(token)
}

func (f diagnosticIPACME) Accept(ctx context.Context, challenge *acme.Challenge) (*acme.Challenge, error) {
	if f.stage == "accept" {
		return nil, errPrivateACME
	}
	return f.fakeIPACME.Accept(ctx, challenge)
}

func (f diagnosticIPACME) WaitAuthorization(ctx context.Context, ip string) (*acme.Authorization, error) {
	if f.stage == "authorize" {
		return nil, errPrivateACME
	}
	return f.fakeIPACME.WaitAuthorization(ctx, ip)
}

func (f diagnosticIPACME) WaitOrder(ctx context.Context, ip string) (*acme.Order, error) {
	if f.stage == "ready" {
		return nil, errPrivateACME
	}
	return f.fakeIPACME.WaitOrder(ctx, ip)
}

func (f diagnosticIPACME) CreateCertFromOrder(ctx context.Context, order *acme.Order, csr []byte, bundle bool) ([][]byte, string, error) {
	switch f.stage {
	case "finalize":
		return nil, "", errPrivateACME
	case "empty chain":
		return nil, "", nil
	case "invalid DER":
		return [][]byte{[]byte("private-marker")}, "", nil
	case "validity", "wrong key", "wrong SAN", "extra SAN":
		issued, _, err := f.fakeIPACME.CreateCertFromOrder(ctx, order, csr, bundle)
		if err != nil {
			return nil, "", err
		}
		leaf, err := x509.ParseCertificate(issued[0])
		if err != nil {
			return nil, "", err
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, "", err
		}
		template := &x509.Certificate{
			SerialNumber: leaf.SerialNumber, IPAddresses: leaf.IPAddresses,
			NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter,
		}
		publicKey := leaf.PublicKey
		switch f.stage {
		case "validity":
			template.NotBefore = f.clock.Now().Add(time.Hour)
		case "wrong key":
			publicKey = &key.PublicKey
		case "wrong SAN":
			template.IPAddresses = []net.IP{ipCertTestV4.AsSlice()}
		case "extra SAN":
			template.DNSNames = []string{"private-marker.example"}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, key)
		return [][]byte{der}, "", err
	}
	return f.fakeIPACME.CreateCertFromOrder(ctx, order, csr, bundle)
}
