//go:build linux

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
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

func readIdentitySecretLine(tty *os.File, prompt io.Writer, label string) ([]byte, error) {
	fd := tty.Fd()
	var old syscall.Termios
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&old)), 0, 0, 0); errno != 0 {
		return nil, errors.New("cannot disable terminal echo")
	}
	noEcho := old
	noEcho.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&noEcho)), 0, 0, 0); errno != 0 {
		return nil, errors.New("cannot disable terminal echo")
	}
	fmt.Fprint(prompt, label)
	defer func() {
		_, _, _ = syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&old)), 0, 0, 0)
		fmt.Fprintln(prompt)
	}()
	line, err := readIdentityLine(bufio.NewReaderSize(tty, 4096))
	if err != nil {
		return nil, errors.New("read passphrase from terminal")
	}
	return line, nil
}
