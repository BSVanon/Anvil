package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDoctorConnectedPeerCountUsesAuthenticatedAdminNode(t *testing.T) {
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	http.DefaultTransport = upgradeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/admin/node" || request.Header.Get("Authorization") != "Bearer operator-token" {
			t.Fatalf("doctor request = %s auth=%q", request.URL.Path, request.Header.Get("Authorization"))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"peers":[{},{},{}]}`)), Header: make(http.Header)}, nil
	})
	if count, ok := doctorOperatorPeerCount("http://127.0.0.1:9333", "operator-token"); !ok || count != 3 {
		t.Fatalf("doctor operator peer count = %d, %t; want 3, true", count, ok)
	}
}
