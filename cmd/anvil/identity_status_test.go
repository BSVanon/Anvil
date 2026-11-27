package main

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestIdentityStatusAddressPolicy(t *testing.T) {
	tests := map[string][]string{
		"":                   {"127.0.0.1:9333"},
		":9444":              {"127.0.0.1:9444"},
		"0.0.0.0:1":          {"127.0.0.1:1"},
		"[::]:2":             {"[::1]:2", "127.0.0.1:2"},
		"127.0.0.2:3":        {"127.0.0.2:3"},
		"[::1]:4":            {"[::1]:4"},
		"192.0.2.2:5":        {"192.0.2.2:5"},
		"api.example.test:6": {"api.example.test:6"},
	}
	for listen, want := range tests {
		got, err := identityStatusAddresses(listen)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v, %v; want %v", listen, got, err, want)
		}
	}
}

func withIdentityStatusSeams(t *testing.T) {
	t.Helper()
	oldClient, oldTimeout, oldInterval, oldWait := identityClient, identityVerifyTimeout, identityVerifyInterval, identityVerifyWait
	identityVerifyTimeout = time.Second
	identityVerifyInterval = time.Millisecond
	t.Cleanup(func() {
		identityClient, identityVerifyTimeout, identityVerifyInterval, identityVerifyWait = oldClient, oldTimeout, oldInterval, oldWait
	})
}

func TestVerifyRunningIdentityPollsDelayedStart(t *testing.T) {
	withIdentityStatusSeams(t)
	calls := 0
	identityClient = &http.Client{Transport: roundTripIdentityFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("not ready")
		}
		return identityStatusResponse(http.StatusOK, `{"identity_key":"expected"}`), nil
	})}
	identityVerifyWait = func(context.Context, time.Duration) bool { return true }
	if err := verifyRunningIdentity([]byte("[node]\napi_listen=\"0.0.0.0:9333\"\n"), "expected"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestVerifyRunningIdentityRejectsRedirectWrongKeyAndNeverReady(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"redirect", http.StatusFound, "", "HTTP 302"},
		{"wrong key", http.StatusOK, `{"identity_key":"other"}`, "different identity"},
		{"never ready", 0, "", "did not report"},
	} {
		t.Run(test.name, func(t *testing.T) {
			withIdentityStatusSeams(t)
			identityClient = &http.Client{Transport: roundTripIdentityFunc(func(*http.Request) (*http.Response, error) {
				if test.status == 0 {
					return nil, errors.New("offline")
				}
				return identityStatusResponse(test.status, test.body), nil
			})}
			identityVerifyWait = func(context.Context, time.Duration) bool { return false }
			err := verifyRunningIdentity([]byte("[node]\napi_listen=\"127.0.0.1:9333\"\n"), "expected")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestIdentityStatusResponseCap(t *testing.T) {
	client := &http.Client{Transport: roundTripIdentityFunc(func(*http.Request) (*http.Response, error) {
		return identityStatusResponse(http.StatusOK, strings.Repeat("x", (1<<20)+1)), nil
	})}
	err := checkIdentityStatus(context.Background(), client, "http://127.0.0.1/status", "expected")
	if err == nil || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatalf("response cap: %v", err)
	}
}

func identityStatusResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

// TestVerifyRunningIdentityTLSPinning uses a loopback listener and is skipped in
// managed sandboxes that deny listen(2); release CI runs it normally.
func TestVerifyRunningIdentityTLSPinning(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable in sandbox: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"identity_key":"expected"}`) }))
	server.Listener = listener
	server.StartTLS()
	defer server.Close()
	certDER := server.Certificate().Raw
	certPath := filepath.Join(t.TempDir(), "api.crt")
	writeCert := func(der []byte) {
		if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCert(certDER)
	withIdentityStatusSeams(t)
	identityClient = &http.Client{Timeout: time.Second}
	identityVerifyWait = func(context.Context, time.Duration) bool { return false }
	config := []byte("[node]\napi_listen=\"" + listener.Addr().String() + "\"\n[api]\ntls_cert=\"" + certPath + "\"\ntls_key=\"unused\"\n")
	if err := verifyRunningIdentity(config, "expected"); err != nil {
		t.Fatalf("matching pin: %v", err)
	}
	mismatch := append([]byte(nil), certDER...)
	mismatch[len(mismatch)-1] ^= 1
	writeCert(mismatch)
	if err := verifyRunningIdentity(config, "expected"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched pin: %v", err)
	}
}

// TestVerifyRunningIdentityWaitsForSlowStatus: a /status reply slower than
// the poll interval is still accepted, because one attempt's deadline is its
// own bound and not the interval between attempts.
func TestVerifyRunningIdentityWaitsForSlowStatus(t *testing.T) {
	withIdentityStatusSeams(t)
	identityVerifyWait = func(context.Context, time.Duration) bool { return false }
	identityClient = &http.Client{Transport: roundTripIdentityFunc(func(req *http.Request) (*http.Response, error) {
		select {
		case <-time.After(50 * time.Millisecond):
			return identityStatusResponse(http.StatusOK, `{"identity_key":"expected"}`), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})}
	if err := verifyRunningIdentity([]byte("[node]\napi_listen=\"127.0.0.1:9333\"\n"), "expected"); err != nil {
		t.Fatalf("slow /status: %v", err)
	}
}
