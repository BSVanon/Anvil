//go:build linux

package main

import (
	"bytes"
	"errors"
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
