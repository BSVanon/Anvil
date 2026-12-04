package netguard

import (
	"strings"
	"testing"
)

func TestGuardFailsOnPlantedViolations(t *testing.T) {
	cases := []struct{ name, rel, src, want string }{
		{"direct dial", "internal/x/x.go", `package x; import "net"; func f() { _, _ = net.Dial("tcp", "a:1") }`, "net.Dial"},
		{"dial timeout", "internal/x/x.go", `package x; import "net"; func f() { _, _ = net.DialTimeout("tcp", "a:1", 0) }`, "net.DialTimeout"},
		{"dialer literal", "internal/x/x.go", `package x; import "net"; var d = &net.Dialer{}`, "net.Dialer"},
		{"lookup host", "internal/x/x.go", `package x; import "net"; func f() { _, _ = net.LookupHost("a") }`, "net.LookupHost"},
		{"resolver", "internal/x/x.go", `package x; import "net"; var r = &net.Resolver{}`, "net.Resolver"},
		{"default resolver", "internal/x/x.go", `package x; import "net"; var r = net.DefaultResolver`, "net.DefaultResolver"},
		{"renamed import", "internal/x/x.go", `package x; import stdnet "net"; func f() { _, _ = stdnet.LookupIP("a") }`, "net.LookupIP"},
		{"tls dial", "internal/x/x.go", `package x; import "crypto/tls"; func f() { _, _ = tls.Dial("tcp", "a:1", nil) }`, "crypto/tls.Dial"},
		{"http client", "internal/x/x.go", `package x; import "net/http"; var c = &http.Client{}`, "net/http.Client"},
		{"http get", "internal/x/x.go", `package x; import "net/http"; func f() { _, _ = http.Get("https://a") }`, "net/http.Get"},
		{"websocket dial", "internal/x/x.go", `package x; import "golang.org/x/net/websocket"; func f() { _, _ = websocket.Dial("ws://a", "", "http://a") }`, "golang.org/x/net/websocket.Dial"},
		{"hand-built transport", "internal/x/x.go", `package x; import "net/http"; var c = &http.Client{Transport: &http.Transport{}}`, "net/http.Transport"},
		{"wallet cli loopback client", "cmd/anvil/wallet_cli_http.go", `package main; import "net/http"; var c = &http.Client{}`, "net/http.Client"},
		{"test hook", "internal/x/x.go", `package x; import "github.com/BSVanon/Anvil/internal/netguard"; func f() { netguard.SetRoundTripperForTest(nil, nil) }`, "netguard.SetRoundTripperForTest:test-only hook in non-test code"},
		{"public client", "internal/x/x.go", `package x; import "github.com/BSVanon/Anvil/internal/netguard"; var c = netguard.PublicClient(netguard.Options{})`, "netguard.Public*:without PublicDo or ErrorClass"},
		{"exchange dialer", "internal/x/x.go", `package x; import "github.com/BSVanon/Anvil/internal/netguard"; var d = netguard.ExchangeDialer(netguard.Options{})`, "netguard.Public*:without PublicDo or ErrorClass"},
		{"ws config DialContext", "internal/x/x.go", `package x; import "golang.org/x/net/websocket"; func f() { c, _ := websocket.NewConfig("ws://a/", "http://a/"); _, _ = c.DialContext(nil) }`, "golang.org/x/net/websocket.Config.DialContext"},
		{"client Transport nil", "internal/x/x.go", `package x; import "net/http"; var c = &http.Client{Transport: nil}`, "net/http.Client"},
		{"dot import net", "internal/x/x.go", `package x; import . "net"; func f() { _, _ = Dial("tcp", "a:1") }`, "net.dot-import"},
		{"dot import netguard", "internal/x/x.go", `package x; import . "github.com/BSVanon/Anvil/internal/netguard"; func f() { SetRoundTripperForTest(nil, nil) }`, "github.com/BSVanon/Anvil/internal/netguard.dot-import"},
		{"resolve TCP", "internal/x/x.go", `package x; import "net"; func f() { _, _ = net.ResolveTCPAddr("tcp", "host.example:1") }`, "net.ResolveTCPAddr"},
		{"reverse proxy", "internal/x/x.go", `package x; import "net/http/httputil"; var p = httputil.NewSingleHostReverseProxy(nil)`, "net/http/httputil.NewSingleHostReverseProxy"},
		{"environment proxy", "internal/x/x.go", `package x; import ("net/http"; "github.com/BSVanon/Anvil/internal/netguard"); func f() { t := netguard.TrustedTransport(netguard.Options{}); t.Proxy = http.ProxyFromEnvironment }`, "net/http.ProxyFromEnvironment"},
		{"replaced DialContext", "internal/x/x.go", `package x; import ("context"; "net"; "github.com/BSVanon/Anvil/internal/netguard"); func f(d func(context.Context, string, string) (net.Conn, error)) { t := netguard.TrustedTransport(netguard.Options{}); t.DialContext = d }`, "netguard.Transport.DialContext:replaced"},
		{"nettest from production", "internal/x/x.go", `package x; import "github.com/BSVanon/Anvil/internal/netguard/nettest"; var _ = nettest.UseAllMode`, "netguard/nettest:production import"},
		{"proxy direct", "internal/x/x.go", `package x; import "golang.org/x/net/proxy"; func f() { _, _ = proxy.Direct.Dial("tcp", "a:1") }`, "golang.org/x/net/proxy.Direct"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, err := scanSource(tc.rel, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			got := violations(tc.rel, found)
			if len(got) != 1 || !strings.HasSuffix(got[0], tc.want) {
				t.Fatalf("violations = %v, want one ending %q", got, tc.want)
			}
		})
	}
}

func TestGuardAcceptsNetguardCallers(t *testing.T) {
	ok := []string{
		`package x; import "github.com/BSVanon/Anvil/internal/netguard"; var c = netguard.TrustedClient(netguard.Options{})`,
		`package x; import "github.com/BSVanon/Anvil/internal/netguard"; var c = netguard.LoopbackClient(netguard.Options{})`,
		`package x; import ("net"; "net/http"); var _ net.Conn; var _ *http.Request; var _ http.Handler`,
		`package x; import "github.com/BSVanon/Anvil/internal/netguard"; func f() { c := netguard.PublicClient(netguard.Options{}); _, _ = netguard.PublicDo(c, nil) }`,
		`package x; import "github.com/BSVanon/Anvil/internal/netguard"; func f() string { c := netguard.PublicClient(netguard.Options{}); _ = c; return netguard.ErrorClass(nil) }`,
	}
	for i, src := range ok {
		found, err := scanSource("internal/x/x.go", []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if got := violations("internal/x/x.go", found); len(got) != 0 {
			t.Errorf("case %d flagged: %v", i, got)
		}
	}
}
