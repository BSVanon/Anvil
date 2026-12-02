package gossip

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gateway"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/websocket"
)

type gatewayMeshCertCache struct {
	host string
	blob []byte
}

const gatewayMeshTestHost = "gateway.test"

type gatewayMeshTLSServer struct {
	meshURL     string
	dialAddress string
	tlsConfig   *tls.Config
	server      *http.Server
	errorLog    *gatewayMeshLogBuffer
}

type gatewayMeshLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *gatewayMeshLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *gatewayMeshLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (c *gatewayMeshCertCache) Get(_ context.Context, key string) ([]byte, error) {
	if key != c.host {
		return nil, autocert.ErrCacheMiss
	}
	return append([]byte(nil), c.blob...), nil
}

func (c *gatewayMeshCertCache) Put(_ context.Context, key string, data []byte) error {
	c.host, c.blob = key, append([]byte(nil), data...)
	return nil
}

func (c *gatewayMeshCertCache) Delete(_ context.Context, key string) error {
	if key == c.host {
		c.blob = nil
	}
	return nil
}

func gatewayMeshTestCertificate(t *testing.T, host string) ([]byte, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: host},
		DNSNames:              []string{host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	var blob bytes.Buffer
	_ = pem.Encode(&blob, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	_ = pem.Encode(&blob, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return blob.Bytes(), roots
}

func startGatewayMeshTLSServer(t *testing.T, mesh http.Handler, writeTimeout time.Duration) gatewayMeshTLSServer {
	t.Helper()
	blob, roots := gatewayMeshTestCertificate(t, gatewayMeshTestHost)
	manager := &autocert.Manager{
		Cache:      &gatewayMeshCertCache{host: gatewayMeshTestHost, blob: blob},
		HostPolicy: autocert.HostWhitelist(gatewayMeshTestHost),
	}
	router := &gateway.Router{API: http.NotFoundHandler(), Mesh: mesh, APIHost: gatewayMeshTestHost}
	server := gateway.NewHTTPSServer("127.0.0.1:0", router, manager, nil)
	server.WriteTimeout = writeTimeout
	errorLog := &gatewayMeshLogBuffer{}
	server.ErrorLog = log.New(errorLog, "", 0)
	hasHTTP11 := false
	for _, proto := range server.TLSConfig.NextProtos {
		if proto == "http/1.1" {
			hasHTTP11 = true
		}
	}
	if !hasHTTP11 {
		t.Fatal("gateway TLS ALPN does not offer HTTP/1.1 for WebSocket upgrades")
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	clientTLS := &tls.Config{
		RootCAs:      roots,
		ServerName:   gatewayMeshTestHost,
		MinVersion:   tls.VersionTLS12,
		MaxVersion:   tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
		NextProtos:   []string{"http/1.1"},
	}
	return gatewayMeshTLSServer{
		meshURL:     fmt.Sprintf("wss://%s:%s/mesh", gatewayMeshTestHost, port),
		dialAddress: listener.Addr().String(),
		tlsConfig:   clientTLS,
		server:      server,
		errorLog:    errorLog,
	}
}

func newGatewayTLSMeshManager(t *testing.T, w wallet.Interface, allowed []string, received chan<- string) *Manager {
	t.Helper()
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{
		Wallet:         w,
		Store:          store,
		LocalInterests: []string{"oracle:"},
		AllowedPeers:   allowed,
		OnEnvelope: func(env *envelope.Envelope) {
			if received == nil {
				return
			}
			select {
			case received <- env.Topic:
			default:
			}
		},
	})
	t.Cleanup(manager.Stop)
	return manager
}

func gatewayMeshEnvelope(t *testing.T, topic string) *envelope.Envelope {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{"ok":true}`, TTL: 60, Timestamp: time.Now().Unix()}
	env.Sign(key)
	return env
}

func awaitGatewayMeshTopic(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("received topic %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %q", want)
	}
}

func TestGatewayTLSMeshGossipsBothWaysAfterWriteTimeout(t *testing.T) {
	walletA, identityA := newIdentity(t)
	walletB, identityB := newIdentity(t)
	receivedA := make(chan string, 1)
	receivedB := make(chan string, 1)
	managerA := newGatewayTLSMeshManager(t, walletA, []string{identityB}, receivedA)
	managerB := newGatewayTLSMeshManager(t, walletB, []string{identityA}, receivedB)

	const writeTimeout = 75 * time.Millisecond
	tlsServer := startGatewayMeshTLSServer(t, managerA.MeshHandler(), writeTimeout)
	if _, _, _, err := managerB.connectPeer(t.Context(), tlsServer.meshURL, connectPeerOptions{tlsConfig: tlsServer.tlsConfig, dialAddress: tlsServer.dialAddress}); err != nil {
		t.Fatalf("connect to gateway TLS mesh: %v", err)
	}

	// The HTTPS server's original absolute WriteTimeout has passed before
	// either application envelope is sent. The upgraded mesh stream must stay
	// alive because the transport cleared that inherited deadline.
	<-time.After(3 * writeTimeout)
	if managerA.PeerCount() != 1 || managerB.PeerCount() != 1 {
		t.Fatalf("peer counts after HTTPS WriteTimeout = %d/%d, want 1/1", managerA.PeerCount(), managerB.PeerCount())
	}
	managerB.BroadcastEnvelope(gatewayMeshEnvelope(t, "oracle:tls:b-to-a"))
	awaitGatewayMeshTopic(t, receivedA, "oracle:tls:b-to-a")
	managerA.BroadcastEnvelope(gatewayMeshEnvelope(t, "oracle:tls:a-to-b"))
	awaitGatewayMeshTopic(t, receivedB, "oracle:tls:a-to-b")
}

func TestGatewayTLSMeshRefusesNonAllowlistedPeer(t *testing.T) {
	walletA, identityA := newIdentity(t)
	walletB, identityB := newIdentity(t)
	managerA := newGatewayTLSMeshManager(t, walletA, []string{"02" + fmt.Sprintf("%064x", 1)}, nil)
	managerB := newGatewayTLSMeshManager(t, walletB, nil, nil)
	connectionLog, err := NewConnectionLog(filepath.Join(t.TempDir(), "connections.jsonl"), 20)
	if err != nil {
		t.Fatal(err)
	}
	managerA.connLog = connectionLog
	tlsServer := startGatewayMeshTLSServer(t, managerA.MeshHandler(), time.Second)
	_, _, _, _ = managerB.connectPeer(t.Context(), tlsServer.meshURL, connectPeerOptions{tlsConfig: tlsServer.tlsConfig, dialAddress: tlsServer.dialAddress})
	<-time.After(100 * time.Millisecond)
	if managerA.PeerCount() != 0 {
		t.Fatalf("listener retained %d peer(s), want zero after allowlist refusal", managerA.PeerCount())
	}
	refused := false
	for _, event := range managerA.RecentConnections(20) {
		if event.Event == "disconnected" && event.Reason == "not_allowed" {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("inbound connection history did not record allowlist refusal: %+v", managerA.RecentConnections(20))
	}

	allowedA := newGatewayTLSMeshManager(t, walletA, []string{identityB}, nil)
	allowedB := newGatewayTLSMeshManager(t, walletB, []string{identityA}, nil)
	allowedServer := startGatewayMeshTLSServer(t, allowedA.MeshHandler(), time.Second)
	if _, _, _, err := allowedB.connectPeer(t.Context(), allowedServer.meshURL, connectPeerOptions{tlsConfig: allowedServer.tlsConfig, dialAddress: allowedServer.dialAddress}); err != nil {
		t.Fatalf("allowlisted TLS mesh control failed: %v", err)
	}
	if allowedA.PeerCount() != 1 || allowedB.PeerCount() != 1 {
		t.Fatalf("allowlisted TLS mesh peer counts = %d/%d, want 1/1", allowedA.PeerCount(), allowedB.PeerCount())
	}
}

func TestGatewayTLSMeshHTTP2RefusedWithoutPanic(t *testing.T) {
	tlsServer := startGatewayMeshTLSServer(t, websocket.Handler(func(*websocket.Conn) {}), time.Second)
	clientTLS := tlsServer.tlsConfig.Clone()
	clientTLS.NextProtos = []string{"h2"}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   clientTLS,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, tlsServer.dialAddress)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, strings.Replace(tlsServer.meshURL, "wss://", "https://", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = gatewayMeshTestHost
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatalf("HTTP/2 mesh request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.ProtoMajor != 2 {
		t.Fatalf("negotiated protocol = %s, want HTTP/2", response.Proto)
	}
	if response.StatusCode != http.StatusHTTPVersionNotSupported {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusHTTPVersionNotSupported)
	}
	_ = tlsServer.server.Close()
	if strings.Contains(strings.ToLower(tlsServer.errorLog.String()), "panic") {
		t.Fatalf("server error log contains panic: %s", tlsServer.errorLog.String())
	}
}
