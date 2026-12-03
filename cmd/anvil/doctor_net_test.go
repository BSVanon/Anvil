package main

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func netResult(t *testing.T, results []doctor.Result, id string) doctor.Result {
	t.Helper()
	for _, result := range results {
		if result.ID == id {
			return result
		}
	}
	t.Fatalf("no %s result in %+v", id, results)
	return doctor.Result{}
}

func loadNetConfig(t *testing.T, doc string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestDoctorNetWarnsOnEachMisconfiguration(t *testing.T) {
	answers := func(string) error { return nil }
	silent := func(string) error { return errors.New("no answer") }
	const proxy = "proxy = 'socks5h://127.0.0.1:9050'\n"
	for _, tc := range []struct {
		name     string
		doc      string
		probe    func(string) error
		id       string
		want     doctor.Status
		contains string
	}{
		{"direct", "", answers, "net.proxy_mode", doctor.StatusOK, "go direct"},
		{"direct skips the probe", "", silent, "net.proxy_answering", doctor.StatusSkipped, "no proxy"},
		{"proxy set but off", "[net]\n" + proxy, answers, "net.proxy_mode", doctor.StatusWarn, "unused"},
		{"onion without a proxy", "[net]\nproxy_mode = 'onion'\n", answers, "net.proxy_mode", doctor.StatusWarn, "unreachable"},
		{"onion with a proxy", "[net]\nproxy_mode = 'onion'\n" + proxy, answers, "net.proxy_mode", doctor.StatusOK, "127.0.0.1:9050"},
		{"all with a live proxy", "[net]\nproxy_mode = 'all'\n" + proxy, answers, "net.proxy_answering", doctor.StatusOK, "answers"},
		{"all with a dead proxy", "[net]\nproxy_mode = 'all'\n" + proxy, silent, "net.proxy_answering", doctor.StatusWarn, "every outbound connection fails"},
		{"onion with a dead proxy", "[net]\nproxy_mode = 'onion'\n" + proxy, silent, "net.proxy_answering", doctor.StatusWarn, ".onion hosts are unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, results := doctorNetReport(loadNetConfig(t, tc.doc), tc.probe)
			result := netResult(t, results, tc.id)
			if result.Status != tc.want {
				t.Fatalf("%s = %+v, want %s", tc.id, result, tc.want)
			}
			found := false
			for _, row := range rows {
				found = found || row.status == tc.want && strings.Contains(row.text, tc.contains)
			}
			if !found {
				t.Fatalf("no %s row mentions %q: %+v", tc.want, tc.contains, rows)
			}
			for _, r := range results {
				if strings.Contains(r.Summary, "127.0.0.1") {
					t.Fatalf("a structured summary names the proxy: %+v", r)
				}
			}
		})
	}
}

// TestDoctorNetWarnsForOnionPeersWithoutAProxy: a .onion host in any
// outbound endpoint key warns, by key, unless a proxy reaches it.
func TestDoctorNetWarnsForOnionPeersWithoutAProxy(t *testing.T) {
	const endpoints = "[mesh]\nseeds = ['wss://abcdefghijklmnop.onion/mesh', 'wss://clear.example.com/mesh']\n" +
		"[[mesh.classes]]\nname = 'feed'\npeers = ['0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66@wss://classpeer.onion/mesh']\nreceive_topics = ['tm_']\n" +
		"[bsv]\nnodes = ['bsvnode.onion:8333']\n"
	never := func(string) error { t.Fatal("no proxy is configured, so nothing may be probed"); return nil }
	rows, results := doctorNetReport(loadNetConfig(t, endpoints), never)
	result := netResult(t, results, "net.onion_endpoints")
	if result.Status != doctor.StatusWarn || result.Fields["unreachable"] != 3 {
		t.Fatalf("net.onion_endpoints = %+v, want warn with unreachable 3", result)
	}
	for _, want := range []string{"mesh.seeds lists the .onion host abcdefghijklmnop.onion", "mesh.classes.peers lists the .onion host classpeer.onion", "bsv.nodes lists the .onion host bsvnode.onion"} {
		found := false
		for _, row := range rows {
			found = found || row.status == doctor.StatusWarn && strings.Contains(row.text, want)
		}
		if !found {
			t.Errorf("no warning row %q in %+v", want, rows)
		}
	}
	if strings.Contains(result.Summary, ".onion host") || strings.Contains(result.Summary, "abcdefghijklmnop") {
		t.Fatalf("the structured summary names a host: %q", result.Summary)
	}

	withProxy := endpoints[:strings.Index(endpoints, "[mesh]")] + "[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'onion'\n" + endpoints
	_, results = doctorNetReport(loadNetConfig(t, withProxy), func(string) error { return nil })
	if result := netResult(t, results, "net.onion_endpoints"); result.Status != doctor.StatusOK || result.Fields["unreachable"] != 0 {
		t.Fatalf("with a proxy, net.onion_endpoints = %+v, want ok with unreachable 0", result)
	}
}

// TestDoctorNetWarnsForLocalEndpointsInModeAll: in mode all, loopback and
// LAN endpoints warn by key with a count, and neither a row nor the
// structured result names an address. Outside mode all the check does not
// apply and prints nothing.
func TestDoctorNetWarnsForLocalEndpointsInModeAll(t *testing.T) {
	const endpoints = "[mesh]\nseeds = ['wss://10.0.0.5/mesh', 'wss://public.example.com/mesh', 'wss://localhost:9333/mesh']\n" +
		"[[mesh.classes]]\nname = 'feed'\npeers = ['0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66@wss://192.168.1.20/mesh']\nreceive_topics = ['tm_']\n" +
		"[bsv]\nnodes = ['127.0.0.1:8333', '[fd00::5]:8333', '[fe80::1%eth0]:8333', '100.64.1.1:8333', '93.184.216.34:8333']\n"
	const proxy = "[net]\nproxy = 'socks5h://proxy.example.net:9050'\n"
	answers := func(string) error { return nil }
	rows, results := doctorNetReport(loadNetConfig(t, proxy+"proxy_mode = 'all'\n"+endpoints), answers)
	result := netResult(t, results, "net.local_endpoints")
	if result.Status != doctor.StatusWarn || result.Fields["count"] != 7 {
		t.Fatalf("net.local_endpoints = %+v, want warn with count 7", result)
	}
	var local []string
	for _, row := range rows {
		if row.id == "net.local_endpoints" {
			local = append(local, row.text)
		}
	}
	for _, want := range []string{"mesh.seeds lists 2 loopback or LAN", "mesh.classes.peers lists 1 loopback or LAN", "bsv.nodes lists 4 loopback or LAN"} {
		if !strings.Contains(strings.Join(local, "\n"), want) {
			t.Errorf("no row %q in %q", want, local)
		}
	}
	for _, text := range append(local, result.Summary) {
		for _, address := range []string{"10.0.0.5", "localhost", "192.168.1.20", "127.0.0.1", "fd00::5", "fe80::1", "100.64.1.1"} {
			if strings.Contains(text, address) {
				t.Errorf("%q names the address %s", text, address)
			}
		}
	}

	for _, mode := range []string{"onion", "off"} {
		rows, results = doctorNetReport(loadNetConfig(t, proxy+"proxy_mode = '"+mode+"'\n"+endpoints), answers)
		if result := netResult(t, results, "net.local_endpoints"); result.Status != doctor.StatusSkipped || result.Code != doctor.CodeNotApplicable {
			t.Errorf("mode %s: net.local_endpoints = %+v, want skipped as not applicable", mode, result)
		}
		for _, row := range rows {
			if row.id == "net.local_endpoints" {
				t.Errorf("mode %s printed a local-endpoint row: %q", mode, row.text)
			}
		}
	}
	_, results = doctorNetReport(loadNetConfig(t, proxy+"proxy_mode = 'all'\n[mesh]\nseeds = ['wss://public.example.com/mesh']\n"), answers)
	if result := netResult(t, results, "net.local_endpoints"); result.Status != doctor.StatusOK || result.Fields["count"] != 0 {
		t.Fatalf("mode all with public endpoints only: net.local_endpoints = %+v, want ok with count 0", result)
	}
}

func TestLocalEndpointHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LOCALHOST.": true, "svc.localhost": true, "127.0.0.1": true, "::1": true, "0.0.0.0": true,
		"10.1.2.3": true, "172.16.0.1": true, "192.168.0.1": true, "100.64.0.1": true, "169.254.169.254": true,
		"fd00::1": true, "fe80::1%eth0": true, "fec0::1": true, "::ffff:192.168.0.1": true,
		"93.184.216.34": false, "2606:4700::1": false, "example.com": false, "abcdefghijklmnop.onion": false,
		"192.0.2.1": false, "": false,
	} {
		if got := localEndpointHost(host); got != want {
			t.Errorf("localEndpointHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestDoctorNetWarningsCountAsIssues: the text doctor counts each net check
// that warns, so mode all with a dead proxy does not end with no issues.
func TestDoctorNetWarningsCountAsIssues(t *testing.T) {
	saved := doctorProxyProbe
	t.Cleanup(func() { doctorProxyProbe = saved })
	doctorProxyProbe = func(string) error { return errors.New("no answer") }
	if got := doctorNetChecks(loadNetConfig(t, "[net]\nproxy_mode = 'all'\nproxy = 'socks5h://127.0.0.1:9050'\n")); got != 1 {
		t.Fatalf("mode all with a dead proxy: %d issue(s), want 1", got)
	}
	if got := doctorNetChecks(loadNetConfig(t, "[net]\nproxy = 'socks5h://127.0.0.1:9050'\n[bsv]\nnodes = ['bsvnode.onion:8333']\n")); got != 2 {
		t.Fatalf("a proxy set while off, and an unreachable .onion node: %d issue(s), want 2", got)
	}
	if got := doctorNetChecks(loadNetConfig(t, "")); got != 0 {
		t.Fatalf("direct with nothing to warn about: %d issue(s), want 0", got)
	}
}

// TestDoctorNetProbesARealDeadProxy runs the production probe against a
// closed local port under mode all.
func TestDoctorNetProbesARealDeadProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cfg := loadNetConfig(t, "[net]\nproxy = 'socks5h://"+addr+"'\nproxy_mode = 'all'\n")
	result := netResult(t, doctorNetResults(cfg), "net.proxy_answering")
	if result.Status != doctor.StatusWarn || result.Fields["answering"] != false {
		t.Fatalf("net.proxy_answering = %+v, want warn with answering false", result)
	}
}

func TestEndpointHost(t *testing.T) {
	for raw, want := range map[string]string{
		"wss://peer.onion/mesh":             "peer.onion",
		"https://user@api.onion:8443/x":     "api.onion",
		"02abc@wss://class.onion/mesh":      "class.onion",
		"node.onion:8333":                   "node.onion",
		"[2001:db8::1]:8333":                "2001:db8::1",
		" bare.example.com ":                "bare.example.com",
		"https://example.com/path?q=.onion": "example.com",
	} {
		if got := endpointHost(raw); got != want {
			t.Errorf("endpointHost(%q) = %q, want %q", raw, got, want)
		}
	}
}
