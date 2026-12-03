package logaddr

import (
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

var addrLiteral = regexp.MustCompile(`\d+\.\d+\.\d+\.\d+|\[[0-9a-fA-F:.%a-z0-9]*:[0-9a-fA-F:.%a-z0-9]*\]|[0-9a-fA-F]{1,4}(:[0-9a-fA-F]{0,4}){2,}`)

func TestErrorLogScrubsEmbeddedAddressesUnderOff(t *testing.T) {
	b := captureStdLog(t)
	l := ErrorLog()
	lines := []string{
		"http: TLS handshake error from 203.0.113.9:51234: read tcp 10.0.0.1:443->203.0.113.9:51234: read: connection reset by peer",
		"http: Accept error: accept tcp 10.0.0.1:443: write tcp 10.0.0.1:443->203.0.113.9:51234: write: broken pipe",
		"http: TLS handshake error from 203.0.113.9:51234: read tcp 10.0.0.1:443->203.0.113.9:51234: i/o timeout",
		"http: panic serving 203.0.113.9:51234: boom\ngoroutine 7 [running]:\nmain.h(0xc000, 198.51.100.4:80, [2001:db8::7]:443)\n\tfile.go:12",
		"http: TLS handshake error from [fe80::1%eth0]:51234: read tcp [fe80::1%eth0]:443->[fe80::2%eth0]:51234: i/o timeout",
		"dial tcp [::ffff:203.0.113.9]:80 and ::ffff:198.51.100.4 and 2001:db8:1234:5678::1",
	}
	SetMode(Off)
	for _, ln := range lines {
		b.Reset()
		l.Print(ln)
		got := b.String()
		if m := addrLiteral.FindString(got); m != "" {
			t.Errorf("address %q survived under off in %q", m, got)
		}
		if strings.Contains(got, "%eth0") {
			t.Errorf("zone survived in %q", got)
		}
	}
	b.Reset()
	l.Print(lines[0])
	if got := b.String(); !strings.Contains(got, "TLS handshake error: read tcp <addr>-><addr>: read: connection reset by peer") {
		t.Errorf("unexpected shape: %q", got)
	}
	b.Reset()
	l.Print(lines[3])
	if got := b.String(); !strings.Contains(got, "goroutine 7 [running]:") || !strings.Contains(got, "file.go:12") {
		t.Errorf("non-address text damaged: %q", got)
	}
	SetMode(Prefix)
	b.Reset()
	l.Print(lines[0])
	if got := b.String(); strings.Contains(got, "203.0.113.9") || strings.Contains(got, "10.0.0.1") || !strings.Contains(got, "203.0.113.0/24") {
		t.Errorf("prefix output %q", got)
	}
	SetMode(Full)
	b.Reset()
	l.Print(lines[0])
	if got := b.String(); !strings.Contains(got, "10.0.0.1:443->203.0.113.9:51234") {
		t.Errorf("full changed the text: %q", got)
	}
}

// A client that resets mid-handshake makes net/http log a "read tcp A->B"
// error that embeds both socket addresses.
func TestResetMidHandshakeLogsNoAddress(t *testing.T) {
	b := captureStdLog(t)
	SetMode(Off)
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Config.ErrorLog = ErrorLog()
	srv.StartTLS()
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// A record header promising a ClientHello that never arrives, then RST.
	_, _ = c.Write([]byte{0x16, 0x03, 0x01, 0x02, 0x00, 0x01})
	_ = c.(*net.TCPConn).SetLinger(0)
	_ = c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(b.String(), "TLS handshake error") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	out := b.String()
	if !strings.Contains(out, "TLS handshake error") {
		t.Fatalf("no handshake error logged: %q", out)
	}
	t.Logf("logged: %s", strings.TrimSpace(out))
	if strings.Contains(out, "127.0.0.1") {
		t.Fatalf("socket address leaked: %q", out)
	}
	if !strings.Contains(out, "read tcp <addr>-><addr>") {
		t.Fatalf("expected a scrubbed read tcp error from the reset, got %q", out)
	}
}
