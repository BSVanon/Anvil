package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	opsKeyA = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	opsKeyB = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func parseOps(t *testing.T, body string) (*Config, error) {
	t.Helper()
	return Parse([]byte("[node]\ndata_dir = \"" + t.TempDir() + "\"\n" + body))
}

func TestOpsUnsetWatchesNothingAndUsesTheDefaultLimit(t *testing.T) {
	cfg, err := parseOps(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Ops.WatchPeers) != 0 || len(cfg.Ops.WatchedPeers()) != 0 {
		t.Fatalf("watch list = %v, want empty (off)", cfg.Ops.WatchPeers)
	}
	if cfg.Ops.PeerSilenceAfter != "15m" || cfg.Ops.PeerSilenceAfterDuration() != 15*time.Minute {
		t.Fatalf("limit = %q / %s, want 15m", cfg.Ops.PeerSilenceAfter, cfg.Ops.PeerSilenceAfterDuration())
	}
}

func TestOpsWatchPeersAcceptsKeysAndNormalizes(t *testing.T) {
	cfg, err := parseOps(t, "[ops]\nwatch_peers = [\""+strings.ToUpper(opsKeyA)+"\", \""+opsKeyB+"\", \""+opsKeyA+"\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Ops.WatchedPeers()
	if len(got) != 2 || got[0] != opsKeyA || got[1] != opsKeyB {
		t.Fatalf("watched = %v, want lowercase, de-duplicated, in order", got)
	}
}

func TestOpsWatchPeersRefusesBadKeysWithAFixedMessage(t *testing.T) {
	const want = "ops.watch_peers entries must be compressed public keys in hex (66 characters)"
	if ErrWatchPeers.Error() != want {
		t.Fatalf("message = %q", ErrWatchPeers.Error())
	}
	for name, bad := range map[string]string{
		"empty":        "",
		"short":        opsKeyA[:64],
		"long":         opsKeyA + "00",
		"not hex":      "02" + strings.Repeat("zz", 32),
		"bad prefix":   "04" + opsKeyA[2:],
		"uncompressed": "04" + strings.Repeat("ab", 64),
		"name":         "peer-one.example",
	} {
		_, err := parseOps(t, "[ops]\nwatch_peers = [\""+opsKeyB+"\", \""+bad+"\"]\n")
		if err != ErrWatchPeers {
			t.Fatalf("%s: err = %v, want ErrWatchPeers", name, err)
		}
		if bad != "" && strings.Contains(err.Error(), bad) {
			t.Fatalf("%s: the refusal echoes the entry", name)
		}
	}
}

func TestOpsPeerSilenceAfterBounds(t *testing.T) {
	for _, ok := range []string{"2m", "120s", "15m", "1h30m", "24h"} {
		cfg, err := parseOps(t, "[ops]\npeer_silence_after = \""+ok+"\"\n")
		if err != nil {
			t.Fatalf("%s refused: %v", ok, err)
		}
		if cfg.Ops.PeerSilenceAfterDuration() <= 0 {
			t.Fatalf("%s parsed as %s", ok, cfg.Ops.PeerSilenceAfterDuration())
		}
	}
	for _, bad := range []string{"1m59s", "30s", "0s", "-5m", "24h1s", "48h", "soon", "15"} {
		_, err := parseOps(t, "[ops]\npeer_silence_after = \""+bad+"\"\n")
		if err == nil || !strings.Contains(err.Error(), "ops.peer_silence_after") {
			t.Fatalf("%s: err = %v, want a refusal naming ops.peer_silence_after", bad, err)
		}
	}
}

func TestOpsWatchPeersCapAtSixtyFourWithAFixedMessage(t *testing.T) {
	list := func(n int) string {
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("02%064x", i+1)[:66]
		}
		return "[ops]\nwatch_peers = [\"" + strings.Join(keys, "\", \"") + "\"]\n"
	}
	if _, err := parseOps(t, list(MaxWatchPeers)); err != nil {
		t.Fatalf("64 entries refused: %v", err)
	}
	_, err := parseOps(t, list(MaxWatchPeers+1))
	if err != ErrWatchPeersCap || err.Error() != "ops.watch_peers lists at most 64 peers" {
		t.Fatalf("65 entries: err = %v, want the fixed cap message", err)
	}
}

// The runtime trims each entry before use, so validation must judge the same
// trimmed text: padding is accepted and normalized, never a silent mismatch.
func TestOpsWatchPeersValidatesTheTrimmedEntry(t *testing.T) {
	cfg, err := parseOps(t, "[ops]\nwatch_peers = [\"  "+strings.ToUpper(opsKeyA)+" \\t\", \""+opsKeyB+"\"]\n")
	if err != nil {
		t.Fatalf("a padded key was refused: %v", err)
	}
	got := cfg.Ops.WatchedPeers()
	if len(got) != 2 || got[0] != opsKeyA || got[1] != opsKeyB {
		t.Fatalf("watched = %q, want trimmed lowercase keys", got)
	}
	if _, err := parseOps(t, "[ops]\nwatch_peers = [\"   \"]\n"); err != ErrWatchPeers {
		t.Fatalf("a blank entry: err = %v, want ErrWatchPeers", err)
	}
}
