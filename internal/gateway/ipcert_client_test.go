package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"testing"

	"golang.org/x/crypto/acme"
)

// The IP certificate ACME client reaches the operator's configured directory
// through its own Trusted client, as the domain-certificate client does. Through
// http.DefaultClient the node's guard sends every origin the operator did not
// name (overlay peers and trackers only) as a Public client, so a private or
// loopback ACME directory would never be reached.
func TestIPCertACMEClientDoesNotUseDefaultClient(t *testing.T) {
	m, err := NewIPCertManager(IPCertConfig{DataDir: t.TempDir(), IPs: []string{"192.0.2.10"}, AcceptTOS: true,
		Profile: "shortlived", Directory: "https://localhost:14000/dir"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client, ok := m.client(key).(*acme.Client)
	if !ok {
		t.Fatalf("IP certificate client is %T, want *acme.Client", m.client(key))
	}
	if client.HTTPClient == nil || client.HTTPClient == http.DefaultClient {
		t.Fatal("IP certificate ACME client uses http.DefaultClient")
	}
	if client.DirectoryURL != "https://localhost:14000/dir" {
		t.Fatalf("directory %q", client.DirectoryURL)
	}
}
