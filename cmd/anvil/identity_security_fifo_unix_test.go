//go:build linux || darwin || freebsd

package main

import (
	"io"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestIdentityBundleRefusesFIFOWithoutOpening(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	fifo := filepath.Join(base, "fifo.identity")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := importIdentity(identityImportOptions{Bundle: fifo, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("FIFO open blocked")
	}
}
