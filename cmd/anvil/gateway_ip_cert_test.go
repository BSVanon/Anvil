package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
)

func TestGatewayIPTLSOffWiring(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Gateway: config.GatewayConfig{
			Enabled: true, APIHost: "vanity.example", APIIPs: []string{testGatewayIPv4},
			HTTPSListen: "127.0.0.1:0", HTTPListen: "127.0.0.1:0",
		},
	}
	cfg.Node.DataDir = dir
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if manager := gatewayIPCertManager(cfg, logger); manager != nil {
		t.Fatal("IP certificate manager was built when ip_tls was unset")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	router := &gateway.Router{APIIPs: gateway.NewAPIIPSet(cfg.Gateway.APIIPs)}
	counters := &gateway.Counters{}
	var servers []*http.Server
	cache := startGatewayTLSContext(ctx, cfg, nil, router, counters, nil, logger, func(server *http.Server) {
		servers = append(servers, server)
		t.Cleanup(func() { _ = server.Close() })
	})
	if _, err := os.Stat(filepath.Join(dir, "acme-ip")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ip_tls off created IP ACME files: %v", err)
	}
	if len(servers) != 2 || servers[0].Addr != cfg.Gateway.HTTPSListen || servers[1].Addr != cfg.Gateway.HTTPListen {
		t.Fatal("ip_tls off changed the listener wiring")
	}
	named := gateway.NewACMEManager(gateway.ACMEManagerConfig{Cache: cache, APIHost: cfg.Gateway.APIHost})
	baseline := gateway.NewHTTPServerWithAPIIPs(cfg.Gateway.HTTPListen, named, nil, cfg.Gateway.APIHost, router.APIIPs)
	for _, target := range []string{
		"http://" + testGatewayIPv4 + "/status?x=y",
		"http://" + testGatewayIPv4 + "/.well-known/acme-challenge/token",
		"http://vanity.example/status?x=y",
		"http://other.example/status?x=y",
	} {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		got, want := httptest.NewRecorder(), httptest.NewRecorder()
		servers[1].Handler.ServeHTTP(got, r)
		baseline.Handler.ServeHTTP(want, r)
		if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) {
			t.Fatalf("ip_tls off changed handler output for %s", target)
		}
	}
}

func TestGatewayIPTLSEnabledWiring(t *testing.T) {
	dir := t.TempDir()
	certDir := filepath.Join(dir, "acme-ip")
	if err := os.Mkdir(certDir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writeDoctorIPCert(t, certDir, testGatewayIPv4, now.Add(-24*time.Hour), now.Add(120*time.Hour))
	cfg := &config.Config{
		Gateway: config.GatewayConfig{
			Enabled: true, IPTLS: "acme", APIIPs: []string{testGatewayIPv4},
			HTTPSListen: "127.0.0.1:0", HTTPListen: "127.0.0.1:0",
		},
	}
	cfg.Node.DataDir = dir
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	router := &gateway.Router{APIIPs: gateway.NewAPIIPSet(cfg.Gateway.APIIPs)}
	var servers []*http.Server
	counters := &gateway.Counters{}
	cache := startGatewayTLSContext(ctx, cfg, nil, router, counters, nil, logger, func(server *http.Server) {
		servers = append(servers, server)
		t.Cleanup(func() { _ = server.Close() })
	})
	cert, err := servers[0].TLSConfig.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil || len(cert.Leaf.IPAddresses) != 1 || cert.Leaf.IPAddresses[0].String() != testGatewayIPv4 {
		t.Fatalf("HTTPS did not immediately use the disk IP certificate: %v", err)
	}
	named := gateway.NewACMEManager(gateway.ACMEManagerConfig{Cache: cache, Counters: counters})
	baseline := gateway.NewHTTPServerWithAPIIPs(cfg.Gateway.HTTPListen, named, nil, "", router.APIIPs)
	got, want := httptest.NewRecorder(), httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "http://"+testGatewayIPv4+"/.well-known/acme-challenge/missing", nil)
	baseline.Handler.ServeHTTP(want, r)
	baselineRefused := counters.ACMERefusedHost.Load()
	servers[1].Handler.ServeHTTP(got, r)
	if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) ||
		baselineRefused != 1 || counters.ACMERefusedHost.Load() != 2 {
		t.Fatalf("missing challenge response or refusal count differs from baseline: got %d, want %d", got.Code, want.Code)
	}
}

func TestDoctorGatewayIPCertificateDiskStatuses(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "acme-ip")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const nearExpiry, missing, expired = "198.51.100.11", "198.51.100.12", "198.51.100.13"
	writeDoctorIPCert(t, dir, testGatewayIPv6, now.Add(-72*time.Hour), now.Add(72*time.Hour))
	writeDoctorIPCert(t, dir, testGatewayIPv4, now.Add(-72*time.Hour), now.Add(72*time.Hour))
	writeDoctorIPCert(t, dir, nearExpiry, now.Add(-72*time.Hour), now.Add(47*time.Hour))
	writeDoctorIPCert(t, dir, expired, now.Add(-72*time.Hour), now.Add(-time.Hour))
	state := fmt.Sprintf(`{%q:{"last_error":"challenge unauthorized"}}`, testGatewayIPv4)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Gateway: config.GatewayConfig{
		Enabled: true, IPTLS: "acme",
		APIIPs: []string{testGatewayIPv6, testGatewayIPv4, nearExpiry, missing, expired},
	}}
	cfg.Node.DataDir = dataDir
	var issues int
	out := captureStdout(t, func() { issues = doctorGatewayIPCerts(cfg, now) })
	for _, want := range []string{
		"✓ gateway.ip_cert " + testGatewayIPv6 + ": certificate expires ",
		"⚠ gateway.ip_cert " + testGatewayIPv4 + ": certificate expires ",
		"last renewal error \"challenge unauthorized\"",
		"⚠ gateway.ip_cert " + nearExpiry + ": certificate expires ",
		"✗ gateway.ip_cert " + missing + ": certificate missing",
		"✗ gateway.ip_cert " + expired + ": certificate expired ",
		"✗ gateway.ip_cert: gateway.acme_accept_tos is false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("terminal output missing %q: %s", want, out)
		}
	}
	if issues != 3 {
		t.Fatalf("doctor issues = %d, want 3", issues)
	}

	inputs := baseDoctorInputs(cfg)
	setParityOuterEdges(&inputs, now)
	want := map[string]doctor.Status{
		testGatewayIPv6: doctor.StatusOK, testGatewayIPv4: doctor.StatusWarn, nearExpiry: doctor.StatusWarn,
		missing: doctor.StatusFail, expired: doctor.StatusFail, "tos": doctor.StatusFail,
	}
	for _, result := range doctor.Collect(context.Background(), inputs).Results {
		if result.ID != "gateway.ip_cert" {
			continue
		}
		ip, ok := result.Fields["ip"].(string)
		if !ok && result.Fields["acme_tos_accepted"] == false {
			ip = "tos"
		}
		if status, expected := want[ip]; !expected || status != result.Status {
			t.Errorf("unexpected structured IP cert result: %+v", result)
		}
		if ip == testGatewayIPv4 && result.Fields["last_renewal_error"] != "authorization" {
			t.Errorf("missing safe renewal error code: %+v", result)
		}
		if ip == testGatewayIPv6 && result.Fields["not_after"] != now.Add(72*time.Hour).Format(time.RFC3339) {
			t.Errorf("missing certificate expiry: %+v", result)
		}
		delete(want, ip)
	}
	if len(want) != 0 {
		t.Errorf("missing structured IP cert results: %v", want)
	}
}

func writeDoctorIPCert(t *testing.T, dir, ip string, start, end time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), IPAddresses: []net.IP{net.ParseIP(ip)}, NotBefore: start, NotAfter: end,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data := append(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	path := filepath.Join(dir, strings.ReplaceAll(ip, ":", "-")+".pem")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
