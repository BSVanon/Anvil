package netguard

import (
	"context"
	"errors"
	"net/url"
	"testing"
)

// localOnlyNames can only name a host on a local network: a single label, or a
// name under a suffix reserved or set aside for private use. Through a proxy
// the node cannot see what such a name resolves to, so a Public client refuses
// the name itself.
var localOnlyNames = []string{
	"nas", "router.lan", "printer.local", "fileserver.internal", "gateway.home.arpa",
	"host.localdomain", "wiki.intranet", "mail.corp", "tv.home", "box.private",
	"NAS", "Router.LAN.", "a.b.printer.local",
}

// TestPublicThroughProxyRefusesLocalOnlyNames: a Public dial in mode all never
// hands a local-only name to the proxy, which would resolve it on its own
// network.
func TestPublicThroughProxyRefusesLocalOnlyNames(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	n := testNetwork(t, socks.url(), "all", newStubResolver(), &directRecorder{})
	for _, name := range localOnlyNames {
		if _, err := n.Dialer(Public, Options{}).DialContext(context.Background(), "tcp", name+":443"); !errors.Is(err, ErrRefused) {
			t.Errorf("Public dial of %q through the proxy = %v, want ErrRefused", name, err)
		}
	}
	if got := socks.seen(); len(got) != 0 {
		t.Fatalf("local-only names reached the proxy: %+v", got)
	}
}

func TestExchangeDialerRefusesLocalOnlyNames(t *testing.T) {
	for _, name := range localOnlyNames {
		if err := checkExchangeAddress(name + ":8333"); !errors.Is(err, ErrRefused) {
			t.Errorf("exchange address %q = %v, want ErrRefused", name, err)
		}
	}
}

func TestCheckPublicURLRefusesLocalOnlyNames(t *testing.T) {
	for _, name := range localOnlyNames {
		u, err := url.Parse("https://" + name + "/q/1")
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckPublicURL(u); !errors.Is(err, ErrRefused) {
			t.Errorf("CheckPublicURL(https://%s) = %v, want ErrRefused", name, err)
		}
	}
}

// Public names, however deep, and names that merely contain a reserved word
// are still public.
func TestPublicNamesStillPass(t *testing.T) {
	for _, name := range []string{
		"example.com", "api.example.com", "a.b.c.example.co.uk", "localnet.example", "lan.example.com",
		"internal.example.com", "local-host.example", "xn--bcher-kva.example", "abcdefghijklmnop.onion", "93.184.216.34",
		"home.example", "corp.example.org", "private.example.net",
	} {
		if err := checkPublicHost(name); err != nil {
			t.Errorf("checkPublicHost(%q) = %v, want nil", name, err)
		}
	}
}

// A Trusted dial is untouched: an operator's own LAN names still work.
func TestTrustedStillReachesLocalNamesThroughTheProxy(t *testing.T) {
	socks := newFakeSOCKS5(t, nil)
	n := testNetwork(t, socks.url(), "all", newStubResolver(), &directRecorder{})
	_, _ = n.Dialer(Trusted, Options{}).DialContext(context.Background(), "tcp", "lan-peer.internal:9333")
	_, _ = n.Dialer(Trusted, Options{}).DialContext(context.Background(), "tcp", "nas:9333")
	if got := socks.seen(); len(got) != 2 {
		t.Fatalf("the proxy saw %+v, want both Trusted names", got)
	}
}
