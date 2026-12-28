package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWatchConfigDefaultsAndValues(t *testing.T) {
	cfg, err := parseOps(t, "")
	if err != nil {
		t.Fatal(err)
	}
	o := cfg.Ops
	if len(o.WatchSites) != 0 || len(o.WatchDoH) != 0 || o.WatchInterval != "15m" ||
		o.WatchVersionHold != "24h" || o.WatchFilesPerPass != 32 {
		t.Fatalf("watch defaults = %+v", o)
	}
	txid := strings.Repeat("AB", 32)
	cfg, err = parseOps(t, fmt.Sprintf(`[ops]
watch_sites = [
  {name="www.example.test", addrs=["192.0.2.1", "2001:0db8::1"], origin="%s_0001"},
  {name="dns.example.test", addrs=["127.0.0.1"], paths=[]},
  {name="paths.example.test", addrs=["::1"], paths=["assets/icon.png", "index.html"]},
]
watch_doh = ["https://dns-a.example.test/dns-query", "https://dns-b.example.test/dns-query"]
watch_interval = "5m"
watch_files_per_pass = 512
watch_version_hold = "720h"
`, txid))
	if err != nil {
		t.Fatal(err)
	}
	o = cfg.Ops
	want := []WatchSiteConfig{
		{Name: "www.example.test", Addrs: []string{"192.0.2.1", "2001:db8::1"}, Origin: strings.ToLower(txid) + "_1", Paths: []string{"index.html"}},
		{Name: "dns.example.test", Addrs: []string{"127.0.0.1"}, Paths: []string{}},
		{Name: "paths.example.test", Addrs: []string{"::1"}, Paths: []string{"assets/icon.png", "index.html"}},
	}
	if !reflect.DeepEqual(o.WatchSites, want) || len(o.WatchDoH) != 2 ||
		o.WatchIntervalDuration() != 5*time.Minute || o.WatchFilesPerPass != 512 ||
		o.WatchVersionHoldDuration() != 720*time.Hour {
		t.Fatalf("watch config = %+v, want sites %+v and configured limits", o, want)
	}
}

func TestWatchConfigRefusals(t *testing.T) {
	const site = `{name="private-sentinel.example", addrs=["192.0.2.1"]}`
	var sites []string
	for i := 0; i < 17; i++ {
		sites = append(sites, fmt.Sprintf(`{name="private-sentinel%d.example", addrs=["192.0.2.1","192.0.2.2","192.0.2.3","192.0.2.4","192.0.2.5","192.0.2.6","192.0.2.7","192.0.2.8"]}`, i))
	}
	var endpoints []string
	for i := 0; i < 9; i++ {
		endpoints = append(endpoints, fmt.Sprintf(`"https://private-sentinel%d.example/dns"`, i))
	}
	const base = `name="private-sentinel.example", addrs=["192.0.2.1"]`
	cases := []struct{ key, value, reason string }{
		{"watch_sites", "[" + strings.Join(sites, ",") + "]", "128 addresses"},
		{"watch_sites", "[" + site + "," + site + "]", " name "},
		{"watch_sites", `[{name="192.0.2.1",addrs=["192.0.2.1"]}]`, " name "},
		{"watch_sites", `[{name="Private-Sentinel.example",addrs=["192.0.2.1"]}]`, " name "},
		{"watch_sites", `[{name="private-sentinel",addrs=["192.0.2.1"]}]`, " name "},
		{"watch_sites", `[{name="private-sentinel.example",addrs=[]}]`, " addrs "},
		{"watch_sites", `[{name="private-sentinel.example",addrs=["224.0.0.1"]}]`, " addrs "},
		{"watch_sites", `[{name="private-sentinel.example",addrs=["::ffff:192.0.2.1%private-sentinel"]}]`, " addrs "},
		{"watch_sites", `[{name="private-sentinel.example",addrs=["192.0.2.1","::ffff:192.0.2.1"]}]`, " addrs "},
		{"watch_sites", `[{name="private-sentinel.example",addrs=["192.0.2.1","192.0.2.2","192.0.2.3","192.0.2.4","192.0.2.5","192.0.2.6","192.0.2.7","192.0.2.8","192.0.2.9"]}]`, " addrs "},
		{"watch_sites", "[{" + base + `,origin="private-sentinel"}]`, " origin "},
		{"watch_sites", "[{" + base + `,paths=["/private-sentinel"]}]`, " paths "},
		{"watch_sites", "[{" + base + `,paths=["private-sentinel\u0085"]}]`, " paths "},
		{"watch_sites", "[{" + base + `,paths=["` + strings.Repeat("p", 513) + `"]}]`, " paths "},
		{"watch_sites", "[{" + base + ",paths=[" + strings.Repeat(`"private-sentinel",`, 64) + `"extra"]}]`, " paths "},
		{"watch_doh", "[" + strings.Join(endpoints, ",") + "]", "unique https"},
		{"watch_doh", `["http://private-sentinel.example/dns"]`, "unique https"},
		{"watch_doh", `["https://private-sentinel@dns.example/dns"]`, "unique https"},
		{"watch_doh", `["https://private-sentinel.example/dns?"]`, "unique https"},
		{"watch_doh", `["https://private-sentinel.example/dns#"]`, "unique https"},
		{"watch_doh", `["https://private-sentinel.example","https://PRIVATE-SENTINEL.example:443/"]`, "unique https"},
		{"watch_interval", `"private-sentinel"`, "between"},
		{"watch_interval", `""`, "between"},
		{"watch_interval", `"4m59s"`, "between"},
		{"watch_interval", `"24h1ns"`, "between"},
		{"watch_files_per_pass", "0", "between"},
		{"watch_files_per_pass", "513", "between"},
		{"watch_files_per_pass", "9223372036854775808", "invalid TOML value"},
		{"watch_version_hold", `""`, "between"},
		{"watch_version_hold", `"59m"`, "between"},
		{"watch_version_hold", `"721h"`, "between"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			_, err := parseOps(t, "[ops]\n"+tc.key+" = "+tc.value+"\n")
			if err == nil || !strings.Contains(err.Error(), "ops."+tc.key) || !strings.Contains(err.Error(), tc.reason) ||
				strings.Contains(strings.ToLower(err.Error()), "private-sentinel") || strings.Contains(err.Error(), tc.value) {
				t.Fatalf("expected a fixed %s refusal for %s, got %v", tc.key, tc.value, err)
			}
		})
	}
	if _, err := parseOps(t, "[ops]\nwatch_sites = ["+strings.Join(sites[:16], ",")+"]\nwatch_doh = ["+strings.Join(endpoints[:8], ",")+"]"); err != nil {
		t.Fatalf("maximum-size watch lists refused: %v", err)
	}
}

func TestWatchUppercaseBaseDecodeRefusal(t *testing.T) {
	const rejected = "9223372036854775808"
	_, err := parseOps(t, "[OPS]\nWATCH_FILES_PER_PASS = "+rejected+"\n")
	if err == nil || err.Error() != "parse config: ops.watch_files_per_pass has an invalid TOML value" {
		t.Fatalf("base error = %v, want a fixed watch setting refusal", err)
	}
}

func TestWatchDoHPortRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, value string
	}{
		{"below range", `["https://private-sentinel.example:0/dns-query"]`},
		{"above range", `["https://private-sentinel.example:65536/dns-query"]`},
		{"empty port", `["https://private-sentinel.example:/dns-query"]`},
		{"duplicate default port", `["https://private-sentinel.example/dns-query","https://PRIVATE-SENTINEL.example:0443/dns-query"]`},
		{"duplicate nondefault port", `["https://private-sentinel.example:1/dns-query","https://private-sentinel.example:01/dns-query"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseOps(t, "[ops]\nwatch_doh = "+tc.value+"\n")
			if err != errWatchDoH {
				t.Fatalf("DoH error = %v, want %v", err, errWatchDoH)
			}
		})
	}
	if _, err := parseOps(t, `[ops]
watch_doh = ["https://dns.example:1/dns-query","https://dns.example:65535/dns-query"]
`); err != nil {
		t.Fatalf("valid boundary ports refused: %v", err)
	}
}
