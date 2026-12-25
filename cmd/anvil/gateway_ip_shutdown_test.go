package main

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

type gatewayShutdownOrderTransport struct {
	http.RoundTripper
	orderURL string
	blocked  chan struct{}
	release  chan struct{}
}

func (tr gatewayShutdownOrderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := tr.RoundTripper.RoundTrip(r)
	if r.URL.String() == tr.orderURL && r.Context().Err() != nil {
		close(tr.blocked)
		<-tr.release
	}
	return resp, err
}

func TestRuntimeCancelsGatewayIPCertWorkers(t *testing.T) {
	order := make(chan string, 2)
	orderCanceled := make(chan struct{}, 2)
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		w.Header().Set("Replay-Nonce", "test-nonce")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/directory":
			fmt.Fprintf(w, `{"newAccount":%q,"newNonce":%q,"newOrder":%q,"meta":{"profiles":{"shortlived":"Short-lived certificates"}}}`,
				origin+"/account", origin+"/nonce", origin+"/order")
		case "/nonce":
			w.WriteHeader(http.StatusOK)
		case "/account":
			w.Header().Set("Location", origin+"/account/1")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"status":"valid"}`)
		case "/order":
			var request struct{ Payload string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			payload, err := base64.RawURLEncoding.DecodeString(request.Payload)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			order <- string(payload)
			<-r.Context().Done()
			orderCanceled <- struct{}{}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		ca.CloseClientConnections()
		ca.Close()
	})
	// Hold cancellation inside the client's order call until the test releases it.
	transport := gatewayShutdownOrderTransport{
		RoundTripper: http.DefaultTransport, orderURL: ca.URL + "/order",
		blocked: make(chan struct{}), release: make(chan struct{}),
	}
	releaseOrder := sync.OnceFunc(func() { close(transport.release) })
	oldClient := gatewayIPACMEHTTPClient
	gatewayIPACMEHTTPClient = &http.Client{Transport: transport}
	t.Cleanup(func() { gatewayIPACMEHTTPClient = oldClient })

	dir := t.TempDir()
	certDir := filepath.Join(dir, "acme-ip")
	if err := os.Mkdir(certDir, 0700); err != nil {
		t.Fatal(err)
	}
	directory := ca.URL + "/directory"
	now := time.Now()
	writeDoctorIPCert(t, certDir, testGatewayIPv6, now.Add(-time.Hour), now.Add(159*time.Hour))
	statePath := filepath.Join(certDir, "state.json")
	state := fmt.Sprintf(`{%q:{"issuer":%q,"attempt_directory":%q}}`, testGatewayIPv6, directory, directory)
	if err := os.WriteFile(statePath, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	readState := func() map[string]json.RawMessage {
		t.Helper()
		data, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var state map[string]json.RawMessage
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	cfg := &config.Config{Gateway: config.GatewayConfig{
		Enabled: true, IPTLS: "acme", APIIPs: []string{testGatewayIPv6, testGatewayIPv4},
		IPACMEDirectory: directory, IPACMEProfile: "shortlived", AcceptTOS: true,
		HTTPSListen: "127.0.0.1:0", HTTPListen: "127.0.0.1:0",
		SitesFile: filepath.Join(dir, "sites.toml"),
	}}
	cfg.Node.DataDir = dir
	rt := &nodeRuntime{cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	wireGateway(cfg, newTestAPIServer(t), rt.logger, trackingDeps{}, rt)
	t.Cleanup(func() {
		// Release a blocked order even if this test finds broken cancellation.
		releaseOrder()
		if rt.cancelGateway != nil {
			rt.cancelGateway()
		}
		ca.CloseClientConnections()
		rt.shutdownHTTPServers()
		if rt.gatewayIPCerts != nil {
			rt.gatewayIPCerts.Wait()
		}
	})
	httpShutdown := make(chan struct{})
	rt.httpServers[0].RegisterOnShutdown(func() { close(httpShutdown) })
	cert, err := rt.httpServers[0].TLSConfig.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil || cert.Leaf.IPAddresses[0].String() != testGatewayIPv6 {
		t.Fatalf("sleeping IP's pair was not served at boot: %v", err)
	}
	select {
	case payload := <-order:
		var req struct {
			Identifiers []struct{ Type, Value string }
		}
		if err := json.Unmarshal([]byte(payload), &req); err != nil || len(req.Identifiers) != 1 ||
			req.Identifiers[0].Type != "ip" || req.Identifiers[0].Value != testGatewayIPv4 {
			t.Fatalf("unexpected ACME order %s: %v", payload, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("IPv4 worker did not reach the order")
	}
	before := readState()
	closed := make(chan struct{})
	go func() {
		rt.close()
		close(closed)
	}()
	select {
	case <-transport.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled order did not reach the worker barrier")
	}
	select {
	case <-orderCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime close did not cancel the ACME order")
	}
	select {
	case <-httpShutdown:
		t.Fatal("HTTP shutdown started before the ACME worker exited")
	case <-time.After(100 * time.Millisecond):
	}
	releaseOrder()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime close did not finish after releasing the order")
	}
	select {
	case <-httpShutdown:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP shutdown did not start after releasing the order")
	}
	if rt.gatewayIPCerts == nil {
		t.Fatal("runtime did not retain its IP certificate workers")
	}
	exited := make(chan struct{})
	go func() {
		rt.gatewayIPCerts.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("IP certificate workers survived runtime close")
	}
	if after := readState(); !reflect.DeepEqual(after, before) {
		t.Fatalf("shutdown changed IP certificate state: before %s, after %s", before, after)
	}
}
