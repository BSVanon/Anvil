package netguard

import (
	"context"
	"errors"
	"net"

	"github.com/BSVanon/Anvil/internal/netguard/proxyconf"
)

// ErrLocalDNSOff is returned by the lookup functions when net.proxy_mode is
// all: names resolve at the proxy there, and a lookup this host made would
// tell its resolver, and anyone watching it, which names the node uses.
var ErrLocalDNSOff = errors.New("netguard: local DNS lookups are off when net.proxy_mode is all")

// LocalDNSAllowed reports whether the process-wide Network permits a DNS
// lookup from this host: mode off and onion do, mode all does not. A caller
// whose check only needs DNS (the doctor's name checks) skips it when this
// is false.
func LocalDNSAllowed() bool {
	return Default().settings.Mode != proxyconf.All
}

func checkLocalDNS(host string) error {
	if processNetwork().settings.Mode == proxyconf.All {
		return ErrLocalDNSOff
	}
	if IsOnion(host) {
		return ErrOnionNeedsProxy
	}
	return nil
}

// LookupTXT looks up the TXT records of name through the system resolver,
// unless net.proxy_mode is all (ErrLocalDNSOff). It is the only TXT lookup
// the node makes: DNS is not a connection netguard can route through a
// SOCKS5 proxy, so under mode all the lookup is refused instead.
func LookupTXT(ctx context.Context, name string) ([]string, error) {
	if err := checkLocalDNS(name); err != nil {
		return nil, err
	}
	return net.DefaultResolver.LookupTXT(ctx, name)
}

// LookupIPAddr looks up host's addresses through the system resolver, with
// the same refusal as LookupTXT.
func LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if err := checkLocalDNS(host); err != nil {
		return nil, err
	}
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// LookupCNAME looks up host's canonical name through the system resolver,
// with the same refusal as LookupTXT.
func LookupCNAME(ctx context.Context, host string) (string, error) {
	if err := checkLocalDNS(host); err != nil {
		return "", err
	}
	return net.DefaultResolver.LookupCNAME(ctx, host)
}

// SystemResolver is a resolver whose lookups go through LookupTXT,
// LookupIPAddr and LookupCNAME, for code that takes a resolver interface.
type SystemResolver struct{}

// LookupTXT is netguard.LookupTXT.
func (SystemResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return LookupTXT(ctx, name)
}

// LookupIPAddr is netguard.LookupIPAddr.
func (SystemResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return LookupIPAddr(ctx, host)
}

// LookupCNAME is netguard.LookupCNAME.
func (SystemResolver) LookupCNAME(ctx context.Context, host string) (string, error) {
	return LookupCNAME(ctx, host)
}
