package gateway

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

func TestPebbleIPCertificates(t *testing.T) {
	bin := os.Getenv("ANVIL_PEBBLE_BIN")
	if bin == "" {
		t.Skip("ANVIL_PEBBLE_BIN is unset")
	}
	dir := os.Getenv("ANVIL_PEBBLE_DIR")
	if dir == "" {
		t.Fatal("ANVIL_PEBBLE_DIR must point to the Pebble checkout with test/config and test/certs")
	}

	ip4, ip6 := netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback()
	http4 := pebbleListen(t, "tcp4", net.JoinHostPort(ip4.String(), "0"))
	http6 := pebbleListen(t, "tcp6", net.JoinHostPort(ip6.String(), strconv.Itoa(http4.Addr().(*net.TCPAddr).Port)))
	httpPort := http4.Addr().(*net.TCPAddr).Port
	acmeAddr, mgmtAddr, tlsPort := pebblePorts(t)
	configPath := pebbleConfig(t, dir, acmeAddr, mgmtAddr, httpPort, tlsPort)
	startPebble(t, bin, dir, configPath)
	client := pebbleHTTPClient(t, dir)
	root := pebbleIssuerRoot(t, client, mgmtAddr)

	clock := newFakeIPClock()
	ips := []string{ip4.String(), ip6.String()}
	directory := "https://" + acmeAddr + "/dir"
	m, err := NewIPCertManager(IPCertConfig{DataDir: t.TempDir(), IPs: ips, AcceptTOS: true, Profile: "shortlived", Directory: directory})
	if err != nil {
		t.Fatal(err)
	}
	m.clock = pebbleClock{clock}
	m.client = func(key *ecdsa.PrivateKey) ipACMEClient {
		return &acme.Client{Key: key, DirectoryURL: directory, HTTPClient: client}
	}
	named := NewACMEManager(ACMEManagerConfig{})
	httpServer := NewHTTPServerWithAPIIPs("", named, nil, "", NewAPIIPSet(ips), m)
	t.Cleanup(func() { _ = httpServer.Close() })
	go pebbleServe(t, httpServer, http4, false)
	go pebbleServe(t, httpServer, http6, false)

	tlsServer := NewHTTPSServerWithIPCerts("", http.NotFoundHandler(), named, nil, m)
	getCertificate := tlsServer.TLSConfig.GetCertificate
	sni := make(chan string, 4)
	tlsServer.TLSConfig.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		sni <- hello.ServerName
		return getCertificate(hello)
	}
	t.Cleanup(func() { _ = tlsServer.Close() })
	tls4 := pebbleListen(t, "tcp4", net.JoinHostPort(ip4.String(), "0"))
	tls6 := pebbleListen(t, "tcp6", net.JoinHostPort(ip6.String(), "0"))
	go pebbleServe(t, tlsServer, tls4, true)
	go pebbleServe(t, tlsServer, tls6, true)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	due1 := awaitPebbleCert(t, m, clock)
	due2 := awaitPebbleCert(t, m, clock)
	first4 := pebbleHandshake(t, tls4.Addr().String(), ip4, root, sni)
	first6 := pebbleHandshake(t, tls6.Addr().String(), ip6, root, sni)
	clock.advance(laterIPCertTime(due1, due2))
	awaitPebbleCert(t, m, clock)
	awaitPebbleCert(t, m, clock)
	next4 := pebbleHandshake(t, tls4.Addr().String(), ip4, root, sni)
	next6 := pebbleHandshake(t, tls6.Addr().String(), ip6, root, sni)
	if first4.SerialNumber.Cmp(next4.SerialNumber) == 0 || first6.SerialNumber.Cmp(next6.SerialNumber) == 0 {
		t.Fatal("at least one IP certificate did not renew past its midpoint")
	}
}

// Pebble issues against real time. Keep the manager on that time until the
// test advances it to renewal, so certificates issued during setup are valid.
type pebbleClock struct{ *fakeIPClock }

func (c pebbleClock) Now() time.Time {
	return laterIPCertTime(time.Now(), c.fakeIPClock.Now())
}

func pebbleListen(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	listener, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func pebblePorts(t *testing.T) (string, string, int) {
	t.Helper()
	// Reserve all three simultaneously to obtain distinct free ports.
	forAddr := func() net.Listener { return pebbleListen(t, "tcp4", "127.0.0.1:0") }
	acme, management, unusedTLS := forAddr(), forAddr(), forAddr()
	defer acme.Close()
	defer management.Close()
	defer unusedTLS.Close()
	return acme.Addr().String(), management.Addr().String(), unusedTLS.Addr().(*net.TCPAddr).Port
}

func pebbleConfig(t *testing.T, dir, acmeAddr, mgmtAddr string, httpPort, tlsPort int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "test/config/pebble-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Pebble map[string]json.RawMessage `json:"pebble"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]any{
		"listenAddress": acmeAddr, "managementListenAddress": mgmtAddr,
		"httpPort": httpPort, "tlsPort": tlsPort,
		"retryAfter": map[string]int{"authz": 1, "order": 1},
	} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		config.Pebble[key] = encoded
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pebble-config.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startPebble(t *testing.T, bin, dir, configPath string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	cmd := exec.CommandContext(ctx, bin, "-config", configPath)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "PEBBLE_VA_ALWAYS_VALID", "PEBBLE_VA_NOSLEEP", "PEBBLE_WFE_NONCEREJECT", "PEBBLE_AUTHZREUSE":
			return true
		default:
			return false
		}
	}), "PEBBLE_VA_NOSLEEP=1", "PEBBLE_WFE_NONCEREJECT=0", "PEBBLE_AUTHZREUSE=0")
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	ready, done := make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			line := scanner.Text()
			t.Log(line)
			if strings.Contains(line, "ACME directory available at:") {
				ready <- struct{}{}
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = cmd.Wait()
	})
	select {
	case <-ready:
	case <-done:
		t.Fatal("Pebble stopped before announcing the directory")
	case <-ctx.Done():
		t.Fatal("Pebble did not announce the directory before startup deadline")
	}
}

func pebbleHTTPClient(t *testing.T, dir string) *http.Client {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(dir, "test/certs/pebble.minica.pem"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("failed to load Pebble's HTTPS CA")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 8 * time.Second}
}

func pebbleIssuerRoot(t *testing.T, client *http.Client, addr string) *x509.CertPool {
	t.Helper()
	url := "https://" + addr + "/roots/0"
	resp, err := client.Get(url)
	if err != nil {
		// Pebble announces the listeners just before binding the sockets.
		<-time.After(200 * time.Millisecond)
		resp, err = client.Get(url)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("Pebble /roots/0 returned %d, read error %v", resp.StatusCode, err)
	}
	root := x509.NewCertPool()
	if !root.AppendCertsFromPEM(data) {
		t.Fatal("management endpoint returned no issuing root")
	}
	return root
}

func pebbleServe(t *testing.T, server *http.Server, ln net.Listener, secure bool) {
	t.Helper()
	var err error
	if secure {
		err = server.ServeTLS(ln, "", "")
	} else {
		err = server.Serve(ln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		t.Error(err)
	}
}

func awaitPebbleCert(t *testing.T, m *IPCertManager, clock *fakeIPClock) time.Time {
	t.Helper()
	select {
	case due := <-clock.waits:
		state, err := readIPCertState(m.store.dir)
		if err != nil {
			t.Fatal(err)
		}
		for ip, entry := range state {
			if entry.LastError != "" {
				t.Fatalf("Pebble order for %s failed: %s", ip, entry.LastError)
			}
		}
		return due
	case <-time.After(35 * time.Second):
		t.Fatal("timed out waiting for Pebble issuance or renewal")
		return time.Time{}
	}
}

func pebbleHandshake(t *testing.T, addr string, ip netip.Addr, root *x509.CertPool, sni <-chan string) *x509.Certificate {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{RootCAs: root, ServerName: ip.String()})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := awaitIPTest(t, sni); got != "" {
		t.Fatalf("IP TLS client sent SNI %q", got)
	}
	leaf := conn.ConnectionState().PeerCertificates[0]
	if err := validateIPLeaf(leaf, ip); err != nil {
		t.Fatal(err)
	}
	if lifetime := leaf.NotAfter.Sub(leaf.NotBefore); lifetime != 6*24*time.Hour-time.Second {
		t.Fatalf("profile lifetime = %v, want Pebble shortlived profile", lifetime)
	}
	return leaf
}
