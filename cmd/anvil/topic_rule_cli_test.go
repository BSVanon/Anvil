package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

// `anvil topic-rule list|set|clear` call the operator routes with the operator
// token and print what they answer.
func TestTopicRuleCLICallsTheRuleRoutes(t *testing.T) {
	const token = "topic-rule-cli-token"
	signer := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"rules":[{"topic":"app:t","signer":"` + signer + `","source":"learned","model":"passthrough","price_sats":5,"declared":true}],"total":1}`))
		case http.MethodPut:
			_, _ = w.Write([]byte(`{"rule":{"topic":"app:t","signer":"` + signer + `","source":"operator","declared":false}}`))
		default:
			_, _ = w.Write([]byte(`{"cleared":true,"declared":true}`))
		}
	}))
	t.Cleanup(ts.Close)
	root := t.TempDir()
	configPath := filepath.Join(root, "anvil.toml")
	body := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	list, asJSON, err := runTopicRule([]string{"list", "-json", "-config", configPath})
	if err != nil || !asJSON || list["total"] != float64(1) {
		t.Fatalf("list = %v json=%v err=%v", list, asJSON, err)
	}
	var text bytes.Buffer
	printTopicRuleResult(&text, list)
	assertContainsAll(t, "list text", text.String(), []string{"app:t", signer, "learned", "passthrough", "declared", "1 rules"})
	set, _, err := runTopicRule([]string{"set", "app:t", signer, "-config", configPath})
	if err != nil || set["rule"] == nil {
		t.Fatalf("set = %v err=%v", set, err)
	}
	cleared, _, err := runTopicRule([]string{"clear", "app:t", "-config", configPath})
	if err != nil || cleared["cleared"] != true {
		t.Fatalf("clear = %v err=%v", cleared, err)
	}
	want := []string{
		"GET /admin/topic-rules ",
		`PUT /admin/topic-rules {"signer":"` + signer + `","topic":"app:t"}`,
		"DELETE /admin/topic-rules?topic=app%3At ",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("routes called = %q, want %q", calls, want)
	}
	for _, bad := range [][]string{nil, {"set"}, {"set", "app:t"}, {"clear"}, {"bogus"}} {
		if _, _, err := runTopicRule(bad); err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("args %v = %v, want usage", bad, err)
		}
	}
}

// The declared signers load from the config, are validated, and take the
// usual `anvil config set` path.
func TestTopicRuleSignersConfigKeys(t *testing.T) {
	signer := "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
	path := configCLIBase(t, "")
	_ = captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, `api.app_payments.topic_rule_signers=["app:x=` + strings.ToUpper(signer) + `"]`})
	})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.API.AppPayments.TopicRuleSignerMap(); !reflect.DeepEqual(got, map[string]string{"app:x": signer}) {
		t.Fatalf("declared = %v", got)
	}
	if cfg.Envelopes.MaxFutureSkewSecs != 600 {
		t.Fatalf("default skew = %d, want 600", cfg.Envelopes.MaxFutureSkewSecs)
	}
	for _, bad := range []string{
		`api.app_payments.topic_rule_signers=["no-equals"]`, `api.app_payments.topic_rule_signers=["a=02zz"]`,
		`api.app_payments.topic_rule_signers=["a=02` + strings.Repeat("cd", 32) + `"]`,
		`api.app_payments.topic_rule_signers=["a=` + signer + `","a=` + signer + `"]`,
		`envelopes.max_future_skew_secs=59`, `envelopes.max_future_skew_secs=86401`,
	} {
		if _, err := config.Parse([]byte("[node]\ndata_dir = \"/tmp/x\"\n" + tomlLineFor(bad))); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
	}
	if _, err := config.Parse([]byte("[node]\ndata_dir = \"/tmp/x\"\n[envelopes]\nmax_future_skew_secs = 60\n")); err != nil {
		t.Fatalf("skew 60 refused: %v", err)
	}
}

func tomlLineFor(assignment string) string {
	section, rest, _ := strings.Cut(assignment, ".")
	if strings.HasPrefix(assignment, "api.app_payments.") {
		return "[api.app_payments]\n" + strings.TrimPrefix(assignment, "api.app_payments.") + "\n"
	}
	return "[" + section + "]\n" + rest + "\n"
}

// Every topic an envelope may carry can be declared: any non-empty string.
func TestTopicRuleSignerAcceptsAnyEnvelopeTopic(t *testing.T) {
	signer := "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	for _, topic := range []string{"a b", strings.Repeat("t", 300), "x=y", "tab\there"} {
		got, gotSigner, err := config.ParseTopicRuleSigner(topic + "=" + signer)
		if err != nil || got != topic || gotSigner != signer {
			t.Fatalf("topic %q = %q, %q, %v", topic, got, gotSigner, err)
		}
	}
	if _, _, err := config.ParseTopicRuleSigner("=" + signer); err == nil {
		t.Fatal("an empty topic was accepted")
	}
}

// A topic is attacker-chosen text, so the listing prints it quoted: a terminal
// escape or a newline never reaches the operator's screen raw.
func TestPrintTopicRuleQuotesTopicsAndShowsExpiry(t *testing.T) {
	hostile := "app:\x1b[2J\nfake line"
	var text bytes.Buffer
	printTopicRuleResult(&text, map[string]any{
		"rules": []any{
			map[string]any{"topic": hostile, "signer": "aa", "source": "learned", "model": "token", "expires_at_ms": float64(1796000000000)},
			map[string]any{"topic": hostile, "signer": "bb", "source": "operator"},
		},
		"total": float64(2),
	})
	out := text.String()
	if strings.ContainsAny(out, "\x1b") || strings.Count(out, "\n") != 3 {
		t.Fatalf("a raw topic reached the output: %q", out)
	}
	assertContainsAll(t, "quoted listing", out, []string{`"app:\x1b[2J\nfake line"`, "expires_at_ms=1796000000000", "no rule yet"})
}
