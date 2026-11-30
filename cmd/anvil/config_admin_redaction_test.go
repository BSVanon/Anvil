package main

import (
	"strings"
	"testing"
)

func TestConfigShowRedactsFreeFormWIFAndTLSKeySuffixes(t *testing.T) {
	path := configCLIBase(t, `
[capabilities]
custom = [{type="remote", wallet_wif="cli-wif-sentinel", client_tls_key="cli-tls-sentinel"}]
`)
	output := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	for _, secret := range []string{"cli-wif-sentinel", "cli-tls-sentinel"} {
		if strings.Contains(output, secret) {
			t.Fatalf("anvil config show leaked %q: %s", secret, output)
		}
	}
	if strings.Count(output, `"<set>"`) < 2 {
		t.Fatalf("anvil config show did not redact both suffix secrets: %s", output)
	}
}
