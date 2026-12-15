package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestProbeContentIsolationDoesNotFollowRedirects(t *testing.T) {
	var probePath string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probePath = r.URL.Path
		http.Redirect(w, r, "/main-host", http.StatusFound)
	}))
	defer server.Close()

	_, err := probeContentIsolationIdentityWithClient(context.Background(), server.URL+"/.well-known/identity", server.Client())
	if !errors.Is(err, doctor.ErrContentIsolationRedirect) {
		t.Fatalf("redirect probe error = %v", err)
	}
	if probePath != "/.well-known/identity" {
		t.Fatalf("probe path = %q", probePath)
	}
	result := doctor.Result{Status: doctor.StatusWarn, Fields: map[string]any{"state": doctor.ContentIsolationStateRedirect}}
	out := captureStdout(t, func() { writeDoctorContentIsolationResult(result, "content.example") })
	if !strings.Contains(out, "the label host redirects instead of serving this node in place") || strings.Contains(out, "DNS") {
		t.Fatalf("redirect warning = %q", out)
	}
}

func TestContentIsolationAccessControlWarningDoesNotBlameDNS(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired} {
		var credentialSent bool
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			credentialSent = r.Header.Get("Authorization") != "" || r.Header.Get("X-Anvil-Auth") != "" || r.Header.Get("X-App-Token") != ""
			w.WriteHeader(status)
		}))
		_, err := probeContentIsolationIdentityWithClient(context.Background(), server.URL+"/.well-known/identity", server.Client())
		server.Close()
		if !errors.Is(err, doctor.ErrContentIsolationAccessControlled) {
			t.Fatalf("HTTP %d probe error = %v", status, err)
		}
		if credentialSent {
			t.Fatalf("HTTP %d probe sent a credential", status)
		}
	}
	result := doctor.Result{Status: doctor.StatusWarn, Fields: map[string]any{"state": doctor.ContentIsolationStateAccessControlled}}
	out := captureStdout(t, func() { writeDoctorContentIsolationResult(result, "content.example") })
	if !strings.Contains(out, "reached a node but /status is priced or gated, so its identity could not be confirmed") || strings.Contains(out, "DNS") {
		t.Fatalf("access-control warning = %q", out)
	}
}
