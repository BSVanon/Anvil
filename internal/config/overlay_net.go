package config

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard/proxyconf"
	"github.com/BurntSushi/toml"
)

func invalidOverlayWarning(overlay []byte, err error) string {
	var watchErr settings.WatchDecodeError
	var siteErr settings.SiteConfigDecodeError
	var handlesErr settings.HandlesDecodeError
	var unknownKey settings.UnknownKeyError
	var rootOnly settings.RootOnlyKeyError
	// These typed refusals name only a canonical key. A lexical scan of
	// malformed TOML could mistake lines from a multiline value for keys.
	if errors.As(err, &watchErr) {
		return fmt.Sprintf("settings: ignored invalid %s: parse settings overlay: %s", settings.OverlayFileName, watchErr.Error())
	}
	if errors.As(err, &siteErr) {
		return fmt.Sprintf("settings: ignored invalid %s: parse settings overlay: %s", settings.OverlayFileName, siteErr.Error())
	}
	if errors.As(err, &handlesErr) {
		return fmt.Sprintf("settings: ignored invalid %s: parse settings overlay: %s", settings.OverlayFileName, handlesErr.Error())
	}
	if errors.As(err, &rootOnly) {
		return fmt.Sprintf("settings: ignored invalid %s: %s", settings.OverlayFileName, rootOnly.Error())
	}
	if errors.As(err, &unknownKey) {
		if ordinal := unknownKey.Ordinal(); ordinal > 0 {
			return fmt.Sprintf("settings: ignored invalid %s: unknown config key at TOML entry %d", settings.OverlayFileName, ordinal)
		}
		return fmt.Sprintf("settings: ignored invalid %s: unknown config key; check the saved overrides", settings.OverlayFileName)
	}
	warning := fmt.Sprintf("settings: ignored invalid %s (error_class=%s)", settings.OverlayFileName, errclass.ErrorClass(err))
	var parseErr toml.ParseError
	if errors.As(err, &parseErr) {
		warning += fmt.Sprintf("; parse settings overlay failed at line %d", parseErr.Position.Line)
	}
	keys := settings.WarningDocumentKeys(overlay, Config{})
	if len(keys) == 0 {
		return warning + "; check the saved overrides"
	}
	return warning + "; check key(s): " + strings.Join(keys, ", ")
}

// netStrictness ranks the proxy modes: off sends everything direct, onion
// sends only .onion hosts through the proxy, all sends everything through it.
func netStrictness(mode proxyconf.Mode) int {
	switch mode {
	case proxyconf.All:
		return 2
	case proxyconf.Onion:
		return 1
	}
	return 0
}

// keepOverlayNet is applied to a config whose settings overlay was readable
// but invalid, and so was dropped for the base. The overlay's [net] part must
// never send direct traffic that the operator routed through the proxy, so it
// is read on its own and applied by these rules, never by loosening the base:
//
//   - an unknown key in [net] is skipped by itself; the valid keys stay;
//   - the overlay's [net] applies only if it is at least as strict as the
//     base's (off < onion < all); at the same strictness the overlay's values
//     win, since they are the newer; at a lower strictness the base's [net] is
//     kept whole;
//   - when the overlay asks for more proxying than the base has, but what it
//     asks for cannot be used (a proxy that is not socks5h://host:port, a mode
//     other than off, onion or all, all with no proxy), the node keeps the
//     strictness asked for with no usable proxy: a connection that needs the
//     proxy is refused, and none goes direct (Config.Net.ProxyUnusable).
//
// The load never fails here. An overlay that is not TOML at all has no
// readable [net] and is left to the usual warning.
func keepOverlayNet(cfg *Config, overlay []byte) {
	var doc map[string]any
	if _, err := toml.Decode(string(overlay), &doc); err != nil {
		return
	}
	raw, present := doc["net"]
	if !present {
		return
	}
	table, ok := raw.(map[string]any)
	if !ok {
		cfg.addWarning(fmt.Sprintf("settings: [net] in the ignored %s is not a table, so the base's net settings apply", settings.OverlayFileName))
		return
	}
	proxy, mode := cfg.Net.Proxy, cfg.Net.ProxyMode
	var unknown []int
	var askedProxy, askedMode, badValue bool
	for index, key := range sortedKeys(table) {
		text, isText := table[key].(string)
		switch key {
		case "proxy":
			askedProxy = true
			badValue = badValue || !isText
			if isText {
				proxy = text
			}
		case "proxy_mode":
			askedMode = true
			badValue = badValue || !isText
			if isText {
				mode = text
			}
		default:
			unknown = append(unknown, index+1)
		}
	}
	if len(unknown) > 0 {
		cfg.addWarning(fmt.Sprintf("settings: [net] in the ignored %s has unknown key(s) at sorted [net] entries %v, which are skipped", settings.OverlayFileName, unknown))
	}
	if !askedProxy && !askedMode {
		return
	}
	base := netStrictness(proxyconf.Mode(cfg.Net.ProxyMode))
	parsed, err := proxyconf.Parse(proxy, mode)
	if err == nil && !badValue {
		applyUsableOverlayNet(cfg, base, parsed, strings.TrimSpace(proxy))
		return
	}
	// What the overlay asks for cannot be used. A bad mode, or a value that is
	// not text, is read as the strictest mode, so that it never loosens.
	asked := proxyconf.All
	m, modeErr := proxyconf.ParseMode(mode)
	if modeErr == nil && !badValue {
		asked = m
	}
	if netStrictness(asked) > base {
		cfg.Net.Proxy, cfg.Net.ProxyMode, cfg.Net.ProxyUnusable = "", string(asked), true
		cfg.addWarning(fmt.Sprintf("settings: [net] in the ignored %s cannot be used (%s), so proxy_mode %q applies with no usable proxy: every outbound connection that needs the proxy is refused, and none goes direct", settings.OverlayFileName, netReason(err, modeErr), asked))
		return
	}
	cfg.addWarning(fmt.Sprintf("settings: [net] in the ignored %s cannot be used (%s), so the base's net settings apply (proxy_mode %q)", settings.OverlayFileName, netReason(err, modeErr), cfg.Net.ProxyMode))
}

// applyUsableOverlayNet applies an overlay [net] that parsed, if it is at
// least as strict as the base.
func applyUsableOverlayNet(cfg *Config, base int, parsed proxyconf.Settings, proxy string) {
	if netStrictness(parsed.Mode) < base {
		cfg.addWarning(fmt.Sprintf("settings: [net] in the ignored %s asks for proxy_mode %q, weaker than the base's %q, so the base's net settings apply", settings.OverlayFileName, parsed.Mode, cfg.Net.ProxyMode))
		return
	}
	if parsed.Mode != proxyconf.Off && string(parsed.Mode) == cfg.Net.ProxyMode && proxy != cfg.Net.Proxy {
		// Same strictness, a different proxy: the traffic stays proxied but
		// goes through another proxy than the base names. The URL is not echoed.
		cfg.addWarning(fmt.Sprintf("settings: the [net] proxy of the ignored %s replaces the base's proxy (same proxy_mode %q); check that it is the proxy you meant", settings.OverlayFileName, parsed.Mode))
	} else if proxy != cfg.Net.Proxy || string(parsed.Mode) != cfg.Net.ProxyMode {
		cfg.addWarning(fmt.Sprintf("settings: the [net] settings of the ignored %s apply because they are at least as strict as the base's (proxy_mode %q)", settings.OverlayFileName, parsed.Mode))
	}
	cfg.Net.Proxy, cfg.Net.ProxyMode = proxy, string(parsed.Mode)
}

// netReason identifies the rejected setting without repeating its value.
func netReason(err, modeErr error) string {
	switch {
	case err == nil:
		return "a value is not text"
	case modeErr != nil:
		return "net.proxy_mode must be off, onion or all"
	default:
		return fmt.Sprintf("check net.proxy for a socks5h://host:port URL (error_class=%s)", errclass.ErrorClass(err))
	}
}

func sortedKeys(table map[string]any) []string {
	keys := make([]string, 0, len(table))
	for key := range table {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
