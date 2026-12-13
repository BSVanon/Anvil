package feeds

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHeartbeatAPIURLFollowsSource(t *testing.T) {
	pub, store, _ := testPublisher(t)
	sources := HeartbeatSources{
		HeightFn: func() uint32 { return 1 },
		PeersFn:  func() int { return 0 },
		TopicsFn: func() map[string]int { return nil },
	}
	pub.publishHeartbeat(300, sources) // nil fn: omitted
	sources.APIURLFn = func() string { return "https://node.example" }
	pub.publishHeartbeat(300, sources)

	envs, err := store.QueryByTopic("mesh:heartbeat", 10)
	if err != nil || len(envs) != 2 {
		t.Fatalf("heartbeats: count=%d error=%v", len(envs), err)
	}
	with, without := 0, 0
	for _, env := range envs {
		var payload map[string]any
		if err := json.Unmarshal([]byte(env.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["api_url"] == "https://node.example" {
			with++
		} else if _, present := payload["api_url"]; !present {
			without++
		}
	}
	if with != 1 || without != 1 {
		t.Fatalf("api_url counts: with=%d without=%d", with, without)
	}
}

func TestHeartbeatEmptyAPIURLIsOmitted(t *testing.T) {
	pub, store, _ := testPublisher(t)
	pub.publishHeartbeat(300, HeartbeatSources{
		HeightFn: func() uint32 { return 1 },
		PeersFn:  func() int { return 0 },
		TopicsFn: func() map[string]int { return nil },
		APIURLFn: func() string { return "" },
	})
	envs, err := store.QueryByTopic("mesh:heartbeat", 10)
	if err != nil || len(envs) != 1 || strings.Contains(envs[0].Payload, "api_url") {
		t.Fatalf("empty api_url must be omitted: %v %v", err, envs)
	}
}

func TestNormalizeAPIURL(t *testing.T) {
	good := map[string]string{
		"https://a.example":        "https://a.example",
		"https://a.example/":       "https://a.example",
		"https://a.example/base/":  "https://a.example/base",
		"https://a.example:8443/x": "https://a.example:8443/x",
	}
	for in, want := range good {
		if got, ok := NormalizeAPIURL(in); !ok || got != want {
			t.Errorf("%q = %q,%v want %q", in, got, ok, want)
		}
	}
	bad := []string{"", "http://a.example", "https://", "https://u:p@a.example", "https://a.example?x=1",
		"https://a.example?", "https://a.example#f", "https://a.example#", "ftp://a.example", "a.example",
		"https://a.example/" + strings.Repeat("a", 512)}
	for _, in := range bad {
		if got, ok := NormalizeAPIURL(in); ok {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestNormalizeAPIURLLowercasesSchemeAndHost(t *testing.T) {
	cases := map[string]string{
		"HTTPS://A.Example/Base/":   "https://a.example/Base",
		"https://Node.Example:8443": "https://node.example:8443",
	}
	for in, want := range cases {
		if got, ok := NormalizeAPIURL(in); !ok || got != want {
			t.Errorf("%q = %q,%v want %q", in, got, ok, want)
		}
	}
}

func TestPublicAPIURLRefusesInternalHosts(t *testing.T) {
	if got, ok := PublicAPIURL("https://Node.Example/api/"); !ok || got != "https://node.example/api" {
		t.Fatalf("public host refused: %q %v", got, ok)
	}
	bad := []string{"https://127.0.0.1", "https://10.0.0.5:8443", "https://169.254.169.254/latest", "https://[::1]",
		"https://[fd00::1]:443", "https://localhost", "https://intranet", "https://a.localhost", "https://node.local",
		"https://node.local.", "http://a.example", "https://127.1", "https://0x7f.1", "https://10.1.2", "https://localhost..",
		"https://node.internal", "https://box.lan", "https://nas.home.arpa"}
	for _, in := range bad {
		if got, ok := PublicAPIURL(in); ok {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}
