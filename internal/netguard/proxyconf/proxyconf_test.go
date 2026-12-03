package proxyconf

import "testing"

func TestParseAcceptsTheThreeModes(t *testing.T) {
	cases := []struct {
		proxy, mode string
		want        Settings
	}{
		{"", "", Settings{Mode: Off}},
		{"", "off", Settings{Mode: Off}},
		{"", " onion ", Settings{Mode: Onion}},
		{"socks5h://127.0.0.1:9050", "onion", Settings{Proxy: "127.0.0.1:9050", Mode: Onion}},
		{"socks5h://127.0.0.1:9050/", "all", Settings{Proxy: "127.0.0.1:9050", Mode: All}},
		{"SOCKS5H://proxy.internal:9050", "all", Settings{Proxy: "proxy.internal:9050", Mode: All}},
		{"socks5h://[::1]:9050", "off", Settings{Proxy: "[::1]:9050", Mode: Off}},
	}
	for _, tc := range cases {
		got, err := Parse(tc.proxy, tc.mode)
		if err != nil || got != tc.want {
			t.Errorf("Parse(%q, %q) = %+v, %v; want %+v", tc.proxy, tc.mode, got, err, tc.want)
		}
	}
}

func TestParseRefusesUnsafeOrUnusableSettings(t *testing.T) {
	cases := []struct{ proxy, mode string }{
		{"", "all"},                                   // all with nothing to go through
		{"", "ALL"},                                   // modes are exact
		{"", "tor"},                                   // unknown mode
		{"socks5://127.0.0.1:9050", "onion"},          // resolves names locally
		{"socks4a://127.0.0.1:9050", "onion"},         // not SOCKS5
		{"http://127.0.0.1:8080", "all"},              // not SOCKS
		{"127.0.0.1:9050", "all"},                     // no scheme
		{"socks5h://127.0.0.1", "all"},                // no port
		{"socks5h://127.0.0.1:0", "all"},              // port out of range
		{"socks5h://127.0.0.1:65536", "all"},          // port out of range
		{"socks5h://:9050", "all"},                    // no host
		{"socks5h://user:pass@127.0.0.1:9050", "all"}, // credentials
		{"socks5h://user@127.0.0.1:9050", "all"},      // credentials
		{"socks5h://127.0.0.1:9050/x", "all"},         // a path
		{"socks5h://127.0.0.1:9050?x=1", "all"},       // a query
		{"socks5h://127.0.0.1:9050#x", "all"},         // a fragment
		{"socks5h:127.0.0.1:9050", "all"},             // opaque
	}
	for _, tc := range cases {
		if got, err := Parse(tc.proxy, tc.mode); err == nil {
			t.Errorf("Parse(%q, %q) = %+v, want an error", tc.proxy, tc.mode, got)
		}
	}
}
