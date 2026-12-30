package errclass

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"syscall"
	"testing"
)

func TestErrorClassFilesystem(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no space", syscall.ENOSPC, "disk_full"},
		{"quota exceeded", syscall.EDQUOT, "disk_full"},
		{"permission", fs.ErrPermission, "permission"},
		{"access denied", syscall.EACCES, "permission"},
		{"operation not permitted", syscall.EPERM, "permission"},
		{"not found", fs.ErrNotExist, "not_found"},
		{"read only", syscall.EROFS, "read_only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("writing store: %w", &fs.PathError{Op: "open", Path: "/private/store", Err: tc.err})
			if got := ErrorClass(wrapped); got != tc.want {
				t.Errorf("wrapped error class = %q, want %q", got, tc.want)
			}
			if got := ErrorClass(errors.Join(errors.New("cleanup failed"), wrapped)); got != tc.want {
				t.Errorf("joined error class = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestErrorClassNetworkPrecedesFilesystem(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{ErrRefused, ClassRefused},
		{ErrOnionNeedsProxy, ClassOnionNeedsProxy},
		{ErrProxyRequired, ClassProxyUnreachable},
		{context.DeadlineExceeded, ClassTimeout},
		{context.Canceled, ClassCanceled},
		{&net.DNSError{Err: "no such host"}, ClassDNS},
		{tls.RecordHeaderError{}, ClassTLS},
		{&net.OpError{Op: "dial", Net: "tcp", Err: syscall.EACCES}, ClassConnect},
	} {
		t.Run(tc.want, func(t *testing.T) {
			if got := ErrorClass(errors.Join(syscall.ENOSPC, tc.err)); got != tc.want {
				t.Errorf("joined error class = %q, want %q", got, tc.want)
			}
		})
	}
}
