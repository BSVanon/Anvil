package logaddr

import (
	"bytes"
	"context"
	"crypto/tls"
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
		{Off, []string{"http: TLS handshake error: error_class=handshake", "http: panic serving: value withheld", "http: server error log withheld"}},
		{Prefix, []string{"error from 203.0.113.0/24: error_class=handshake", "http: panic serving: value withheld", "http: server error log withheld from 203.0.113.0/24"}},
		{Full, []string{"from 203.0.113.9:51234: error_class=handshake", "http: panic serving: value withheld", "http: server error log withheld from 203.0.113.9:1"}},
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

func TestUnsupportedALPNLogsFixedHandshakeClass(t *testing.T) {
	for _, mode := range []Mode{Off, Prefix, Full} {
		t.Run(mode.String(), func(t *testing.T) {
			out := captureHTTPErrorLog(t)
			SetMode(mode)
			srv := httptest.NewUnstartedServer(http.NotFoundHandler())
			srv.Config.ErrorLog = ErrorLog()
			srv.StartTLS()
			defer srv.Close()
			raw, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client := tls.Client(raw, &tls.Config{
				InsecureSkipVerify: true, // This test stops at ALPN negotiation.
				NextProtos:         []string{"fixture-protocol"},
			})
			if err := client.HandshakeContext(ctx); err == nil {
				t.Fatal("server accepted an unsupported ALPN protocol")
			}
			want := "http: TLS handshake error"
			if addr := Format(mode, raw.LocalAddr().String()); addr != "" {
				want += " from " + addr
			}
			want += ": error_class=handshake\n"
			if got := awaitHTTPErrorLog(t, out); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestUnknownHTTPErrorLogLineIsWithheld(t *testing.T) {
	for _, tc := range []struct {
		mode Mode
		want string
	}{
		{Off, "http: server error log withheld\n"},
		{Prefix, "http: server error log withheld from 203.0.113.0/24\n"},
		{Full, "http: server error log withheld from 203.0.113.9:51234\n"},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			out := captureHTTPErrorLog(t)
			SetMode(tc.mode)
			ErrorLog().Print("unfamiliar diagnostic from client 203.0.113.9:51234: fixture-token\nfixture-second-line")
			if got := awaitHTTPErrorLog(t, out); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
