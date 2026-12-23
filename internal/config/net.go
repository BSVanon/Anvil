package config

import (
	"fmt"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard/proxyconf"
	"github.com/BurntSushi/toml"
)

// NetConfig is the [net] section: how the node reaches the outside world.
//
//	[net]
//	proxy      = "socks5h://127.0.0.1:9050" # a SOCKS5 proxy; names resolve at the proxy
//	proxy_mode = "off"                      # off | onion | all
//
// Under "onion" only .onion hosts go through the proxy. Under "all" every
// outbound connection does, and fails when the proxy does not answer. A
// .onion host is never reachable without a proxy. HTTPS_PROXY, HTTP_PROXY and
// NO_PROXY are ignored in every mode, including off; net.proxy is the only
// outbound proxy setting.
type NetConfig struct {
	Proxy     string `toml:"proxy"`
	ProxyMode string `toml:"proxy_mode"`

	// ProxyUnusable is set when a settings overlay that was ignored as
	// invalid asked for proxying with a proxy that cannot be used. The node
	// then runs ProxyMode with no usable proxy: every connection that needs
	// the proxy is refused and none goes direct. It is never read from TOML.
	ProxyUnusable bool `toml:"-" json:"-"`
}

// finalizeNet validates [net] and normalizes the mode so the effective
// configuration always shows one of off, onion or all. A [net] key the node
// does not know is an error rather than a warning: a misspelled proxy_mode
// would otherwise send traffic direct that the operator meant to proxy.
func finalizeNet(cfg *Config, md toml.MetaData) error {
	var unknown []string
	for _, k := range md.Undecoded() {
		if len(k) > 0 && k[0] == "net" {
			unknown = append(unknown, k.String())
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("net: unknown [net] key(s): %s", strings.Join(unknown, ", "))
	}
	settings, err := proxyconf.Parse(cfg.Net.Proxy, cfg.Net.ProxyMode)
	if err != nil {
		return err
	}
	cfg.Net.Proxy = strings.TrimSpace(cfg.Net.Proxy)
	cfg.Net.ProxyMode = string(settings.Mode)
	return nil
}
