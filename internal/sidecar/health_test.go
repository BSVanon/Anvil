package sidecar

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealthTracksPendingFailureRecoveryAndRemoval(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	probed := make(chan struct{}, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" || req.RequestURI != "/probe" {
			t.Error("unexpected health request")
		}
		w.WriteHeader(int(status.Load()))
		probed <- struct{}{}
	}))
	defer upstream.Close()

	r := New(t.TempDir(), nil)
	entry := DefaultEntry("x", upstream.URL)
	entry.HealthPath = "/probe"
	if err := r.Add(entry); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.Status("x"); !ok || got.Healthy || !got.LastChecked.IsZero() {
		t.Fatalf("new status = %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("loaded entry did not get an immediate probe")
	}
	cancel()
	<-done

	// Drive successive probe results synchronously.
	r.probe(t.Context(), r.services["x"])
	if got, ok := r.Status("x"); !ok || got.Healthy || got.LastError == "" || got.LastChecked.IsZero() {
		t.Fatalf("failing status = %+v", got)
	}
	status.Store(http.StatusNoContent)
	r.probe(t.Context(), r.services["x"])
	if got, ok := r.Status("x"); !ok || !got.Healthy || got.LastError != "" {
		t.Fatalf("recovered status = %+v", got)
	}
	status.Store(http.StatusFound)
	r.probe(t.Context(), r.services["x"])
	if r.Healthy("x") {
		t.Fatal("non-2xx response marked healthy")
	}
	if err := r.Remove("x"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Status("x"); ok {
		t.Fatal("removed entry still has health status")
	}
}

func TestRunningRegistryProbesImmediatelyOnAdd(t *testing.T) {
	probed := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		probed <- struct{}{}
	}))
	defer upstream.Close()
	r := New(t.TempDir(), nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	if err := r.Add(DefaultEntry("x", upstream.URL)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("added entry did not get an immediate probe")
	}
}
