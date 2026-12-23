package config

import (
	"strings"
	"testing"
)

func TestOpsDefaultsAreOff(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Ops.AlertWebhookURL != "" || cfg.Ops.Enabled() {
		t.Fatalf("ops is not off by default: %#v", cfg.Ops)
	}
}

func TestOpsURLIsHTTPSOrLoopbackHTTPWithAFixedMessage(t *testing.T) {
	const secret = "token-sentinel-9f3"
	const key = "alert_webhook_url"
	for _, ok := range []string{
		"https://monitor.example/ping/" + secret,
		"https://monitor.example:8443/ping?key=" + secret,
		"http://127.0.0.1:9999/" + secret, "http://localhost/" + secret, "http://[::1]:8080/" + secret,
	} {
		if _, err := Parse([]byte("[ops]\n" + key + " = '" + ok + "'\n")); err != nil {
			t.Fatalf("%s=%s refused: %v", key, ok, err)
		}
	}
	fixed := "ops." + key + " must be an https URL; http is accepted only for a loopback host"
	for _, bad := range []string{
		"http://monitor.example/" + secret, "ftp://monitor.example/" + secret, "monitor.example/" + secret,
		"https:///" + secret, "//monitor.example/" + secret, "https://monitor.example/#" + secret, "http://10.0.0.5/" + secret,
		"https://%zz/" + secret, "  http://monitor.example/" + secret,
	} {
		_, err := Parse([]byte("[ops]\n" + key + " = '" + bad + "'\n"))
		if err == nil || !strings.Contains(err.Error(), fixed) {
			t.Fatalf("%s=%q: error = %v, want %q", key, bad, err, fixed)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "monitor.example") {
			t.Fatalf("%s=%q: the refusal repeats the URL: %v", key, bad, err)
		}
	}
}

func TestOpsURLIsTrimmedAndEnables(t *testing.T) {
	cfg, err := Parse([]byte("[ops]\nalert_webhook_url = ' https://monitor.example/a '\n"))
	if err != nil || cfg.Ops.AlertWebhookURL != "https://monitor.example/a" || !cfg.Ops.Enabled() {
		t.Fatalf("%#v %v", cfg.Ops, err)
	}
}
