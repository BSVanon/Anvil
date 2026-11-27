//go:build linux

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

var (
	identityTerminalGet = func(fd uintptr, state *syscall.Termios) error {
		_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(state)), 0, 0, 0)
		if errno != 0 {
			return errno
		}
		return nil
	}
	identityTerminalSet = func(fd uintptr, state *syscall.Termios) error {
		_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(state)), 0, 0, 0)
		if errno != 0 {
			return errno
		}
		return nil
	}
	identityTerminalExit   = os.Exit
	identityTerminalNotify = signal.Notify
	identityTerminalStop   = signal.Stop
)

func readIdentityTerminalPassphrase(stderr io.Writer, confirm bool) ([]byte, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, errors.New("no controlling terminal; use --passphrase-stdin for non-interactive use")
	}
	defer tty.Close()
	first, err := readIdentitySecretLine(tty, stderr, "Passphrase: ")
	if err != nil {
		return nil, err
	}
	if !identityPassphraseLongEnough(first) {
		wipeBytes(first)
		return nil, fmt.Errorf("passphrase must be at least %d characters", identityMinPassphrase)
	}
	if !confirm {
		return first, nil
	}
	second, err := readIdentitySecretLine(tty, stderr, "Confirm passphrase: ")
	if err != nil {
		wipeBytes(first)
		return nil, err
	}
	defer wipeBytes(second)
	if !bytes.Equal(first, second) {
		wipeBytes(first)
		return nil, errors.New("passphrases do not match")
	}
	return first, nil
}

func readIdentitySecretLine(tty *os.File, prompt io.Writer, label string) (line []byte, err error) {
	fd := tty.Fd()
	var old syscall.Termios
	if identityTerminalGet(fd, &old) != nil {
		return nil, errors.New("cannot disable terminal echo")
	}
	noEcho := old
	noEcho.Lflag &^= syscall.ECHO
	signals := make(chan os.Signal, 1)
	done := make(chan struct{})
	handlerDone := make(chan struct{})
	identityTerminalNotify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		defer close(handlerDone)
		select {
		case sig := <-signals:
			handleIdentityTerminalSignal(fd, &old, prompt, sig)
		case <-done:
		}
	}()
	if identityTerminalSet(fd, &noEcho) != nil {
		identityTerminalStop(signals)
		close(done)
		<-handlerDone
		return nil, errors.New("cannot disable terminal echo")
	}
	fmt.Fprint(prompt, label)
	defer func() {
		if restoreErr := identityTerminalSet(fd, &old); restoreErr != nil {
			wipeBytes(line)
			line = nil
			err = fmt.Errorf("restore terminal echo: %w", restoreErr)
		}
		identityTerminalStop(signals)
		close(done)
		<-handlerDone
		fmt.Fprintln(prompt)
	}()
	line, err = readIdentityLine(bufio.NewReaderSize(tty, 4096))
	if err != nil {
		return nil, errors.New("read passphrase from terminal")
	}
	return line, nil
}

func handleIdentityTerminalSignal(fd uintptr, old *syscall.Termios, output io.Writer, sig os.Signal) {
	if err := identityTerminalSet(fd, old); err != nil {
		fmt.Fprintf(output, "\nfailed to restore terminal echo: %v\n", err)
	} else {
		fmt.Fprintln(output)
	}
	code := 1
	switch sig {
	case syscall.SIGINT:
		code = 130
	case syscall.SIGTERM:
		code = 143
	case syscall.SIGHUP:
		code = 129
	}
	identityTerminalExit(code)
}
