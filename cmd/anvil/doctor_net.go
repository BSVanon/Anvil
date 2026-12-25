package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/netguard/proxyconf"
)

const doctorProxyProbeTimeout = 3 * time.Second

// doctorProxyProbe asks the configured proxy for a SOCKS5 greeting. Tests
// replace it.
var doctorProxyProbe = func(proxyURL string) error {
	return netguard.ProbeProxy(context.Background(), proxyURL, doctorProxyProbeTimeout)
}

// netRow is one line of the text doctor, tagged with the check it belongs
// to. Text rows may name the operator's own configured proxy and .onion
// endpoints, never a loopback or LAN address; structured results carry
// counts only.
type netRow struct {
	id     string
	status doctor.Status
	text   string
}

// configEndpoint is the host of one configured outbound endpoint and the
// config key that lists it.
type configEndpoint struct{ key, host string }

// doctorNetChecks prints the Outbound Network section of the text doctor
// and returns its issue count: one for each check that warns or fails.
func doctorNetChecks(cfg *config.Config) int {
	rows, results := doctorNetReport(cfg, doctorProxyProbe)
	for _, row := range rows {
		switch row.status {
		case doctor.StatusOK:
			pass("%s", row.text)
		case doctor.StatusWarn:
			warn("%s", row.text)
		default:
			skip("%s", row.text)
		}
	}
	return doctorNetIssues(results)
}

// doctorNetIssues counts the checks that warn or fail.
func doctorNetIssues(results []doctor.Result) int {
	issues := 0
	for _, result := range results {
		if result.Status == doctor.StatusWarn || result.Status == doctor.StatusFail {
			issues++
		}
	}
	return issues
}

// doctorNetResults is the structured form of the same checks, observed on
// each CLI report and each operator API doctor request.
func doctorNetResults(cfg *config.Config) []doctor.Result {
	_, results := doctorNetReport(cfg, doctorProxyProbe)
	return results
}

// doctorRefreshResults is what the operator API observes afresh on each
// doctor request.
func doctorRefreshResults(cfg *config.Config) []doctor.Result {
	return append(append(doctorAutomaticResults(cfg), doctorNetResults(cfg)...), doctorNetworkResults(cfg)...)
}

func doctorNetReport(cfg *config.Config, probe func(string) error) ([]netRow, []doctor.Result) {
	mode := proxyconf.Mode(strings.TrimSpace(cfg.Net.ProxyMode))
	if mode == "" {
		mode = proxyconf.Off
	}
	proxyAddr, _ := proxyconf.ParseProxy(cfg.Net.Proxy) // Load already refused an invalid value
	proxySet := proxyAddr != ""
	var rows []netRow
	var results []doctor.Result
	add := func(id string, status doctor.Status, code doctor.Code, summary, text string, fields map[string]any) {
		rows = append(rows, netRow{id: id, status: status, text: text})
		results = append(results, doctor.Result{ID: id, Status: status, Code: code, Summary: summary, Fields: fields})
	}

	modeFields := map[string]any{"mode": string(mode), "proxy_set": proxySet}
	switch {
	case cfg.Net.ProxyUnusable:
		add("net.proxy_mode", doctor.StatusWarn, "", "the proxy settings cannot be used",
			fmt.Sprintf("net.proxy_mode = %s but the proxy settings in the ignored settings.toml cannot be used, so every outbound connection that needs the proxy is refused and none goes direct; fix or remove the [net] section in settings.toml", mode), modeFields)
	case mode == proxyconf.Off && !proxySet:
		add("net.proxy_mode", doctor.StatusOK, "", "outbound connections go direct",
			"outbound connections go direct (net.proxy_mode = off)", modeFields)
	case mode == proxyconf.Off:
		add("net.proxy_mode", doctor.StatusWarn, "", "a proxy is set but the proxy mode is off",
			"net.proxy is set but net.proxy_mode is off, so the proxy is unused; set net.proxy_mode = onion or all", modeFields)
	case mode == proxyconf.Onion && !proxySet:
		add("net.proxy_mode", doctor.StatusWarn, "", "proxy mode onion has no proxy",
			"net.proxy_mode = onion but net.proxy is empty: .onion hosts are unreachable", modeFields)
	case mode == proxyconf.Onion:
		add("net.proxy_mode", doctor.StatusOK, "", "only .onion hosts go through the proxy",
			fmt.Sprintf(".onion hosts go through the proxy at %s; everything else goes direct", proxyAddr), modeFields)
	default:
		add("net.proxy_mode", doctor.StatusOK, "", "every outbound connection goes through the proxy",
			fmt.Sprintf("every outbound connection goes through the proxy at %s, and fails when it is down", proxyAddr), modeFields)
	}

	if cfg.Net.ProxyUnusable {
		add("net.proxy_answering", doctor.StatusSkipped, doctor.CodeNotConfigured, "no usable proxy",
			"proxy check: no usable proxy", nil)
	} else if mode == proxyconf.Off || !proxySet {
		add("net.proxy_answering", doctor.StatusSkipped, doctor.CodeNotConfigured, "no proxy is in use",
			"proxy check: no proxy in use", nil)
	} else if err := probe(cfg.Net.Proxy); err != nil {
		consequence := ".onion hosts are unreachable"
		if mode == proxyconf.All {
			consequence = "every outbound connection fails"
		}
		add("net.proxy_answering", doctor.StatusWarn, "", "the proxy does not answer",
			fmt.Sprintf("the proxy at %s does not answer: %s until it does", proxyAddr, consequence),
			map[string]any{"answering": false})
	} else {
		add("net.proxy_answering", doctor.StatusOK, "", "the proxy answers",
			fmt.Sprintf("the proxy at %s answers", proxyAddr), map[string]any{"answering": true})
	}

	// unreachable counts the configured .onion endpoints no proxy reaches:
	// zero when there are none, or when the proxy carries them.
	onion := doctorEndpoints(cfg, netguard.IsOnion)
	reachable := proxySet && (mode == proxyconf.Onion || mode == proxyconf.All)
	switch {
	case len(onion) == 0:
		add("net.onion_endpoints", doctor.StatusOK, "", "no .onion endpoint is configured",
			"no .onion endpoint is configured", map[string]any{"unreachable": 0})
	case reachable:
		add("net.onion_endpoints", doctor.StatusOK, "", "configured .onion endpoints go through the proxy",
			fmt.Sprintf("%d configured .onion endpoint(s) go through the proxy", len(onion)), map[string]any{"unreachable": 0})
	default:
		results = append(results, doctor.Result{ID: "net.onion_endpoints", Status: doctor.StatusWarn,
			Summary: "a .onion endpoint is configured with no proxy to reach it", Fields: map[string]any{"unreachable": len(onion)}})
		for _, endpoint := range onion {
			rows = append(rows, netRow{id: "net.onion_endpoints", status: doctor.StatusWarn, text: fmt.Sprintf(
				"%s lists the .onion host %s, but no proxy reaches it; set net.proxy and net.proxy_mode = onion or all",
				endpoint.key, endpoint.host)})
		}
	}

	// In mode all every configured endpoint goes through the proxy, which
	// refuses this machine's loopback and LAN addresses or cannot reach
	// them. Rows name the key and a count, never the address.
	switch local := doctorEndpoints(cfg, localEndpointHost); {
	case mode != proxyconf.All:
		results = append(results, doctor.Result{ID: "net.local_endpoints", Status: doctor.StatusSkipped,
			Code: doctor.CodeNotApplicable, Summary: "configured endpoints go through the proxy only in mode all"})
	case len(local) == 0:
		add("net.local_endpoints", doctor.StatusOK, "", "no configured endpoint is a loopback or LAN address",
			"no configured endpoint is a loopback or LAN address", map[string]any{"count": 0})
	default:
		results = append(results, doctor.Result{ID: "net.local_endpoints", Status: doctor.StatusWarn,
			Summary: "a loopback or LAN endpoint is configured, and mode all sends it through the proxy", Fields: map[string]any{"count": len(local)}})
		for _, group := range countByKey(local) {
			rows = append(rows, netRow{id: "net.local_endpoints", status: doctor.StatusWarn, text: fmt.Sprintf(
				"%s lists %d loopback or LAN endpoint(s); net.proxy_mode = all sends them through the proxy, which refuses or cannot reach them; list an address the proxy reaches, or use net.proxy_mode = onion",
				group.key, group.count)})
		}
	}
	return rows, results
}

// localEndpointHost reports whether host names this machine or its LAN:
// localhost, a name under .localhost, or a loopback, private, CGNAT,
// link-local, unique-local, site-local or unspecified address.
func localEndpointHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	switch class, _ := netguard.RefusedClass(addr); class {
	case "unspecified", "loopback", "private", "cgnat", "link-local", "ula", "site-local":
		return true
	}
	return false
}

type keyCount struct {
	key   string
	count int
}

// countByKey counts endpoints per config key, in the order keys first appear.
func countByKey(endpoints []configEndpoint) []keyCount {
	var out []keyCount
	index := make(map[string]int)
	for _, endpoint := range endpoints {
		i, ok := index[endpoint.key]
		if !ok {
			i = len(out)
			index[endpoint.key] = i
			out = append(out, keyCount{key: endpoint.key})
		}
		out[i].count++
	}
	return out
}

// doctorEndpoints lists the configured outbound endpoints whose host
// matches.
func doctorEndpoints(cfg *config.Config, match func(host string) bool) []configEndpoint {
	var out []configEndpoint
	add := func(key string, values ...string) {
		for _, value := range values {
			if host := endpointHost(value); host != "" && match(host) {
				out = append(out, configEndpoint{key: key, host: host})
			}
		}
	}
	add("mesh.seeds", cfg.Mesh.Seeds...)
	for _, class := range cfg.Mesh.Classes {
		add("mesh.classes.peers", class.Peers...)
	}
	add("mesh.bond_check_url", cfg.Mesh.BondCheckURL)
	add("overlay.named_peers", cfg.Overlay.NamedPeers...)
	add("overlay.ship_trackers", cfg.Overlay.SHIPTrackers...)
	add("overlay.slap_trackers", cfg.Overlay.SLAPTrackers...)
	add("bsv.nodes", cfg.BSV.Nodes...)
	add("bsv.header_fallback_peers", cfg.BSV.HeaderFallbackPeers...)
	add("arc.url", cfg.ARC.URL)
	add("arc.taal_url", cfg.ARC.SecondaryURL)
	for _, broadcaster := range cfg.ARC.Broadcasters {
		add("arc.broadcasters.url", broadcaster.URL)
	}
	add("providers.whatsonchain_url", cfg.Providers.WhatsOnChainURL)
	add("providers.bananablocks_url", cfg.Providers.BananaBlocksURL)
	add("providers.bitails_url", cfg.Providers.BitailsURL)
	return out
}

// endpointHost extracts the host from a URL, a host:port, a bare host, or
// an identity@URL peer entry.
func endpointHost(raw string) string {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "://"); i >= 0 {
		if at := strings.LastIndex(s[:i], "@"); at >= 0 {
			s = s[at+1:]
		}
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		return u.Hostname()
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	return s
}
