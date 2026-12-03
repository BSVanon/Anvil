package logaddr

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func captureStdLog(t *testing.T) *syncBuf {
	t.Helper()
	b := &syncBuf{}
	old, flags := log.Writer(), log.Flags()
	log.SetOutput(b)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(old); log.SetFlags(flags); SetMode(Off) })
	return b
}

func TestErrorLogRewritesSegments(t *testing.T) {
	b := captureStdLog(t)
	l := ErrorLog()
	lines := []string{
		"http: TLS handshake error from 203.0.113.9:51234: EOF",
		"http: panic serving [2001:db8:1234:5678::1]:443: boom",
		"http2: server: error reading preface from client 203.0.113.9:1: bad",
	}
	for _, mode := range []struct {
		m    Mode
		want []string
	}{
		{Off, []string{"http: TLS handshake error: EOF", "http: panic serving: boom", "http2: server: error reading preface: bad"}},
		{Prefix, []string{"error from 203.0.113.0/24: EOF", "serving 2001:db8:1234::/48: boom", "from client 203.0.113.0/24: bad"}},
		{Full, []string{"from 203.0.113.9:51234: EOF", "serving [2001:db8:1234:5678::1]:443: boom", "from client 203.0.113.9:1: bad"}},
	} {
		SetMode(mode.m)
		b.Reset()
		for _, ln := range lines {
			l.Print(ln)
		}
		for _, w := range mode.want {
			if !strings.Contains(b.String(), w) {
				t.Errorf("mode %v: output %q lacks %q", mode.m, b.String(), w)
			}
		}
		if mode.m != Full && strings.Contains(b.String(), "203.0.113.9") {
			t.Errorf("mode %v leaked the address: %q", mode.m, b.String())
		}
	}
}

// A bad TLS handshake against a real listener must leave no address in the
// log under the default setting.
func TestBadTLSHandshakeLogsNoAddressByDefault(t *testing.T) {
	for _, tc := range []struct {
		mode     Mode
		wantAddr string // substring that must appear ("" = no address may)
	}{{Off, ""}, {Prefix, "127.0.0.0/24"}, {Full, "127.0.0.1:"}} {
		b := captureStdLog(t)
		SetMode(tc.mode)
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.Config.ErrorLog = ErrorLog()
		srv.StartTLS()
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(bytes.Repeat([]byte("not a handshake\r\n"), 4))
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(b.String(), "TLS handshake error") && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		_ = c.Close()
		srv.Close()
		out := b.String()
		if !strings.Contains(out, "TLS handshake error") {
			t.Fatalf("mode %v: no handshake error logged: %q", tc.mode, out)
		}
		if tc.wantAddr == "" && strings.Contains(out, "127.0.0.1") {
			t.Fatalf("default logged the client address: %q", out)
		}
		if tc.wantAddr != "" && !strings.Contains(out, tc.wantAddr) {
			t.Fatalf("mode %v: %q lacks %q", tc.mode, out, tc.wantAddr)
		}
	}
}
