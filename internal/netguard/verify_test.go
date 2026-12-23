package netguard

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestLoopbackClientVerifiedRefusesBeforeAnyRequestIsWritten(t *testing.T) {
	var seen atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
	}))
	defer server.Close()

	refuse := errors.New("refused")
	client := LoopbackClientVerified(Options{}, func(net.Conn) error { return refuse })
	if _, err := client.Get(server.URL); !errors.Is(err, refuse) {
		t.Fatalf("err=%v, want the verifier's error", err)
	}
	if seen.Load() != 0 {
		t.Fatalf("the server saw %d requests after the verifier refused", seen.Load())
	}

	var verified atomic.Int32
	client = LoopbackClientVerified(Options{}, func(net.Conn) error { verified.Add(1); return nil })
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if seen.Load() != 1 || verified.Load() != 1 {
		t.Fatalf("seen=%d verified=%d", seen.Load(), verified.Load())
	}
}

func TestLocalTransportVerifiedRefuses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	refuse := errors.New("refused")
	client := &http.Client{Transport: LocalTransportVerified(Options{}, func(net.Conn) error { return refuse })}
	if _, err := client.Get(server.URL); !errors.Is(err, refuse) {
		t.Fatalf("err=%v", err)
	}
}
