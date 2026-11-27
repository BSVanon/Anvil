//go:build linux

package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestIdentityTerminalSignalsRestoreEchoAndExitCode(t *testing.T) {
	oldSet, oldExit := identityTerminalSet, identityTerminalExit
	t.Cleanup(func() { identityTerminalSet, identityTerminalExit = oldSet, oldExit })
	for _, test := range []struct {
		sig  syscall.Signal
		code int
	}{{syscall.SIGINT, 130}, {syscall.SIGTERM, 143}, {syscall.SIGHUP, 129}} {
		restored, exited := false, 0
		identityTerminalSet = func(uintptr, *syscall.Termios) error { restored = true; return nil }
		identityTerminalExit = func(code int) { exited = code }
		handleIdentityTerminalSignal(1, &syscall.Termios{}, &bytes.Buffer{}, test.sig)
		if !restored || exited != test.code {
			t.Errorf("signal %v restored=%v exit=%d", test.sig, restored, exited)
		}
	}
}

func TestIdentityTerminalRegistersSignalsBeforeDisablingEcho(t *testing.T) {
	oldGet, oldSet := identityTerminalGet, identityTerminalSet
	oldNotify, oldStop := identityTerminalNotify, identityTerminalStop
	t.Cleanup(func() {
		identityTerminalGet, identityTerminalSet = oldGet, oldSet
		identityTerminalNotify, identityTerminalStop = oldNotify, oldStop
	})
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := writer.WriteString("secret\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var calls []string
	identityTerminalGet = func(uintptr, *syscall.Termios) error { return nil }
	identityTerminalNotify = func(chan<- os.Signal, ...os.Signal) { calls = append(calls, "notify") }
	identityTerminalSet = func(uintptr, *syscall.Termios) error {
		if len(calls) == 1 {
			calls = append(calls, "disable")
		} else {
			calls = append(calls, "restore")
		}
		return nil
	}
	identityTerminalStop = func(chan<- os.Signal) { calls = append(calls, "stop") }
	if _, err := readIdentitySecretLine(reader, io.Discard, "Passphrase: "); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(calls, ","), "notify,disable,restore,stop"; got != want {
		t.Fatalf("terminal call order = %s, want %s", got, want)
	}
}

func TestIdentityTerminalReportsFailedSignalRestore(t *testing.T) {
	oldSet, oldExit := identityTerminalSet, identityTerminalExit
	t.Cleanup(func() { identityTerminalSet, identityTerminalExit = oldSet, oldExit })
	identityTerminalSet = func(uintptr, *syscall.Termios) error { return errors.New("ioctl failed") }
	identityTerminalExit = func(int) {}
	var output bytes.Buffer
	handleIdentityTerminalSignal(1, &syscall.Termios{}, &output, syscall.SIGINT)
	if !bytes.Contains(output.Bytes(), []byte("failed to restore terminal echo")) {
		t.Fatalf("output = %q", output.String())
	}
}
