package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

// refusedAddressCases lists every class a Public client refuses, with the
// IPv4-mapped form of each IPv4 class and the NAT64 and 6to4 forms that
// carry a refused IPv4 address.
var refusedAddressCases = []struct {
	addr, class string
}{
	{"0.0.0.0", "unspecified"},
	{"0.1.2.3", "unspecified"},
	{"::", "unspecified"},
	{"127.0.0.1", "loopback"},
	{"127.255.255.254", "loopback"},
	{"::1", "loopback"},
	{"10.0.0.1", "private"},
	{"172.16.0.1", "private"},
	{"172.31.255.254", "private"},
	{"192.168.1.1", "private"},
	{"100.64.0.1", "cgnat"},
	{"100.127.255.254", "cgnat"},
	{"169.254.169.254", "link-local"},
	{"fe80::1", "link-local"},
	{"fe80::1%eth0", "link-local"},
	{"fc00::1", "ula"},
	{"fd12:3456:789a::1", "ula"},
	{"fec0::1", "site-local"},
	{"224.0.0.1", "multicast"},
	{"239.255.255.250", "multicast"},
	{"ff02::1", "multicast"},
	{"ff0e::1", "multicast"},
	{"240.0.0.1", "reserved"},
	{"255.255.255.255", "reserved"},
	{"::7f00:1", "ipv4-compatible"},
	{"::a00:1", "ipv4-compatible"},
	{"64:ff9b:1::1", "nat64-local"},
	// Special-use ranges.
	{"192.0.0.1", "ietf-protocol"},
	{"192.0.0.170", "ietf-protocol"},
	{"192.0.0.192", "ietf-protocol"},
	{"198.18.0.1", "benchmarking"},
	{"198.19.255.254", "benchmarking"},
	{"192.0.2.1", "documentation"},
	{"198.51.100.1", "documentation"},
	{"203.0.113.1", "documentation"},
	{"192.88.99.1", "6to4-relay"},
	{"::ffff:0:7f00:1", "ipv4-translated"},
	{"::ffff:0:a00:1", "ipv4-translated"},
	{"::ffff:0:808:808", "ipv4-translated"},
	{"100::1", "discard"},
	{"2001:db8::1", "documentation"},
	{"2001:2::1", "benchmarking"},
	{"2001:2:0:ffff::1", "benchmarking"},
	{"3fff::1", "documentation"},
	{"3fff:fff:ffff::1", "documentation"},
	{"5f00::1", "reserved"},
	{"5f00:ffff::1", "reserved"},
	{"100:0:0:1::1", "discard"},
	{"2001:0:4136:e378:8000:63bf:80ff:fffe", "teredo"},
	{"2001:0:7f00:1::1", "teredo"},
	{"::ffff:192.0.0.192", "ietf-protocol"},
	{"64:ff9b::c000:2ff", "documentation"},
	// IPv4-mapped forms of every IPv4 class.
	{"::ffff:0.0.0.0", "unspecified"},
	{"::ffff:127.0.0.1", "loopback"},
	{"::ffff:7f00:1", "loopback"},
	{"::ffff:10.0.0.1", "private"},
	{"::ffff:172.16.0.1", "private"},
	{"::ffff:192.168.0.1", "private"},
	{"::ffff:100.64.0.1", "cgnat"},
	{"::ffff:169.254.0.1", "link-local"},
	{"::ffff:224.0.0.1", "multicast"},
	{"::ffff:240.0.0.1", "reserved"},
	// Translation prefixes that carry a refused IPv4 address.
	{"64:ff9b::7f00:1", "loopback"},
	{"64:ff9b::a00:1", "private"},
	{"2002:7f00:1::1", "loopback"},
	{"2002:c0a8:101::1", "private"},
}

var allowedAddresses = []string{
	"8.8.8.8", "1.1.1.1", "93.184.216.34",
	"100.63.255.255", "100.128.0.0", "172.15.255.255", "172.32.0.0",
	"169.253.255.255", "223.255.255.255",
	"192.0.1.255", "192.0.3.0", "198.17.255.255", "198.20.0.0", "192.88.98.255", "192.88.100.0",
	"2606:4700:4700::1111", "2a00:1450:4001::1", "2001:1::1", "2001:db7::1", "2001:db9::1",
	"::ffff:8.8.8.8", "64:ff9b::808:808", "2002:808:808::1",
}

func TestRefusedClassCoversEveryClass(t *testing.T) {
	for _, tc := range refusedAddressCases {
		class, bad := RefusedClass(netip.MustParseAddr(tc.addr))
		if !bad || class != tc.class {
			t.Errorf("RefusedClass(%s) = %q, %v; want %q, true", tc.addr, class, bad, tc.class)
		}
	}
	for _, s := range allowedAddresses {
		if class, bad := RefusedClass(netip.MustParseAddr(s)); bad {
			t.Errorf("RefusedClass(%s) refused it as %q", s, class)
		}
	}
	if _, bad := RefusedClass(netip.Addr{}); !bad {
		t.Error("the zero Addr must be refused")
	}
}

// TestPublicDialRefusesEveryClass dials each refused literal through a
// Public Dialer, direct and through the proxy: each is refused with
// ErrRefused before any connection is attempted.
func TestPublicDialRefusesEveryClass(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	for _, mode := range []struct{ proxy, mode string }{{"", "off"}, {socks.url(), "onion"}, {socks.url(), "all"}} {
		direct := &directRecorder{}
		resolver := newStubResolver()
		n := testNetwork(t, mode.proxy, mode.mode, resolver, direct)
		d := n.Dialer(Public, Options{})
		for _, tc := range refusedAddressCases {
			_, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort(tc.addr, "443"))
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.class) {
				t.Errorf("mode %s: dial %s: want ErrRefused naming %q, got %v", mode.mode, tc.addr, tc.class, err)
			}
			if strings.Contains(err.Error(), tc.addr) {
				t.Errorf("mode %s: the refusal names the destination: %v", mode.mode, err)
			}
		}
		if got := direct.seen(); len(got) != 0 {
			t.Errorf("mode %s: refused addresses were dialed: %v", mode.mode, got)
		}
		if resolver.total() != 0 {
			t.Errorf("mode %s: a literal address was resolved", mode.mode)
		}
	}
	if got := socks.seen(); len(got) != 0 {
		t.Fatalf("refused addresses reached the proxy: %v", got)
	}
}

func TestCheckPublicHostRefusesLocalAndNumericNames(t *testing.T) {
	for _, host := range []string{"", "localhost", "LOCALHOST.", "api.localhost", "127.1", "0x7f.1", "0x7F000001", "2130706433", "1.2.3.4.", "10.0.0.1", "::1", "::ffff:127.0.0.1"} {
		if err := checkPublicHost(host); !errors.Is(err, ErrRefused) {
			t.Errorf("checkPublicHost(%q) = %v, want ErrRefused", host, err)
		}
	}
	for _, host := range []string{"example.com", "Example.COM.", "1.example", "xn--p1ai.example", "abcdefghijklmnop.onion", "8.8.8.8", "2606:4700:4700::1111"} {
		if err := checkPublicHost(host); err != nil {
			t.Errorf("checkPublicHost(%q) = %v, want nil", host, err)
		}
	}
}

// TestCheckPublicHostSyntax: a Public host that is not an ASCII LDH
// hostname is refused before anything resolves or dials it.
func TestCheckPublicHostSyntax(t *testing.T) {
	long := strings.Repeat("a", 63)
	for _, host := range []string{
		"127.0.0.1%lo", "10.0.0.1%eth0", "127.0.0.1%25lo", "127.0.0.1..", "localhost..", "a..example.com",
		".example.com", "..", "example.com ", " example.com", "exa mple.com", "ex\tample.com", "ex\x00ample.com",
		"ex\x7fample.com", "ｌｏｃａｌｈｏｓｔ", "bücher.example", "[::1]", "x.onion%00", "-a.example.com",
		"a-.example.com", "a_b.example.com", long + "a.example.com", strings.Repeat(long+".", 4) + "com",
	} {
		if err := checkPublicHost(host); !errors.Is(err, ErrRefused) {
			t.Errorf("checkPublicHost(%q) = %v, want ErrRefused", host, err)
		}
	}
	for _, host := range []string{
		"xn--bcher-kva.example", "a-b.example.com", long + ".example.com", "example.com.",
		strings.Repeat(long+".", 3) + strings.Repeat("a", 61), // 253 characters
	} {
		if err := checkPublicHost(host); err != nil {
			t.Errorf("checkPublicHost(%q) = %v, want nil", host, err)
		}
	}
}

func TestCheckPublicURL(t *testing.T) {
	// A Public client has no plaintext option: http and ws are refused.
	cases := []struct {
		raw string
		ok  bool
	}{
		{"https://example.com/push", true},
		{"wss://example.com/mesh", true},
		{"HTTPS://example.com/", true},
		{"http://example.com/", false},
		{"ws://example.com/", false},
		{"HTTP://example.com/", false},
		{"ftp://example.com/", false},
		{"https://user:pass@example.com/", false},
		{"https://127.0.0.1/", false},
		{"https://[::ffff:10.0.0.1]/", false},
		{"https://[fe80::1%25eth0]/", false},
		{"https://localhost:8443/", false},
		{"https://0x7f.1/", false},
		{"https://127.0.0.1../", false},
		{"https://127.0.0.1%25lo/", false},
		{"https://%EF%BD%8Cocalhost/", false},
		{"https://[::ffff:0:7f00:1]/", false},
		{"https:///path", false},
		{"https://abcdefghijklmnop.onion/", true},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		err = CheckPublicURL(u)
		if (err == nil) != tc.ok {
			t.Errorf("CheckPublicURL(%s) = %v, want ok=%v", tc.raw, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrRefused) {
			t.Errorf("CheckPublicURL(%s): %v does not wrap ErrRefused", tc.raw, err)
		}
	}
	if err := CheckPublicURL(nil); !errors.Is(err, ErrRefused) {
		t.Errorf("a nil URL must be refused, got %v", err)
	}
}

// TestPublicSocketControl checks the socket-level backstop a real Public
// direct dial installs on its net.Dialer.
func TestPublicSocketControl(t *testing.T) {
	for _, address := range []string{"127.0.0.1:80", "[::ffff:10.0.0.1]:443", "[::1]:443", "169.254.169.254:80", "[fe80::1%lo]:80", "not-an-ip:80", "garbage"} {
		if err := publicSocketControl("tcp", address, nil); !errors.Is(err, ErrRefused) {
			t.Errorf("publicSocketControl(%s) = %v, want ErrRefused", address, err)
		}
	}
	for _, address := range []string{"8.8.8.8:443", "[2606:4700:4700::1111]:443"} {
		if err := publicSocketControl("tcp", address, nil); err != nil {
			t.Errorf("publicSocketControl(%s) = %v, want nil", address, err)
		}
	}
}

// TestPublicDirectDialUsesSocketControl calls the production direct dialer
// a Public client uses straight at a real loopback listener, skipping the
// address checks before it: the socket check alone refuses it. A Trusted
// dial to the same listener is allowed.
func TestPublicDirectDialUsesSocketControl(t *testing.T) {
	n, err := New("", "off")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	dial := n.directDialer(Public, 0)
	if _, err := dial(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", port)); !errors.Is(err, ErrRefused) {
		t.Fatalf("the Public direct dialer reached loopback: %v", err)
	}
	if _, err := n.Dialer(Trusted, Options{}).DialContext(context.Background(), "tcp", ln.Addr().String()); err != nil {
		t.Fatalf("a Trusted dial to loopback must be allowed, got %v", err)
	}
}
