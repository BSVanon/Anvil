package config

import (
	"os"
	"strings"
	"testing"
)

// testCompressedKey1/2 are syntactically valid (shape-only) compressed
// secp256k1 public keys in hex for forward_peers fixtures — not real
// curve points, matching isCompressedPubKeyHex's own shape-only check
// (66 hex characters, a "02" or "03" prefix; it mirrors
// internal/gossip's isCompressedKeyHex exactly, which is equally
// shape-only). Deliberately mixed case, so the round-trip test below
// also confirms Load does not normalise case.
const (
	testCompressedKey1 = "02AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	testCompressedKey2 = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestMessagingInboxQuotaDefaults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		toml     string
		messages int64
		bytes    int64
	}{
		{name: "omitted", messages: 5000, bytes: 67108864},
		{name: "explicit zero", toml: "[messaging]\nmax_inbox_messages = 0\nmax_inbox_bytes = 0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.toml))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Messaging; got.MaxInboxMessages != tc.messages || got.MaxInboxBytes != tc.bytes {
				t.Fatalf("inbox limits = %d messages, %d bytes, want %d messages, %d bytes",
					got.MaxInboxMessages, got.MaxInboxBytes, tc.messages, tc.bytes)
			}
		})
	}
}

// TestMessagingPrivacyDefaultsAndOverrides covers the four new
// [messaging] keys directly: default-when-absent (at the *default*
// ttl_seconds, where forward_copy_ttl's own default does NOT need
// clamping — the clamp-at-small-ttl_seconds case is
// TestMessagingPrivacy_ClampAgainstSmallTTLSeconds below), explicit
// overrides including the meaningful zero/false values, the
// forward_copy_ttl>=ttl_seconds clamp on an EXPLICIT (not defaulted)
// value, and forward_peers/home_hosts TOML list round-tripping verbatim
// (case-folding/normalisation happens downstream in
// gossip.NewForwardPeerFilter and messaging.HomeResolver, not at config
// load). Moved out of config_test.go, which was over the
// 600-line cap.
func TestMessagingPrivacyDefaultsAndOverrides(t *testing.T) {
	// Absent [messaging] section entirely: every default applies,
	// including forward_copy_ttl's default 24h against the default
	// ttl_seconds=604800 (no clamp triggered).
	f, _ := os.CreateTemp("", "anvil-cfg-msgpriv-absent-*.toml")
	f.WriteString("[node]\nname = \"test\"\n")
	f.Close()
	defer os.Remove(f.Name())
	cfg, err := Load(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if got := *cfg.Messaging.ForwardCopyTTLSeconds; got != defaultForwardCopyTTLSeconds {
		t.Fatalf("forward_copy_ttl default = %d, want %d", got, defaultForwardCopyTTLSeconds)
	}
	if !*cfg.Messaging.OperatorReadsAllBoxes {
		t.Fatal("operator_reads_all_boxes default = false, want true")
	}
	if len(cfg.Messaging.ForwardPeers) != 0 || len(cfg.Messaging.HomeHosts) != 0 {
		t.Fatalf("forward_peers/home_hosts should default empty: %+v / %+v", cfg.Messaging.ForwardPeers, cfg.Messaging.HomeHosts)
	}

	// Explicit forward_copy_ttl=0 ("never store but still relay")
	// must be preserved, not treated as absent-and-defaulted.
	f2, _ := os.CreateTemp("", "anvil-cfg-msgpriv-zero-*.toml")
	f2.WriteString("[messaging]\nforward_copy_ttl = 0\noperator_reads_all_boxes = false\n")
	f2.Close()
	defer os.Remove(f2.Name())
	cfg, err = Load(f2.Name())
	if err != nil {
		t.Fatal(err)
	}
	if got := *cfg.Messaging.ForwardCopyTTLSeconds; got != 0 {
		t.Fatalf("explicit forward_copy_ttl=0 = %d, want 0", got)
	}
	if *cfg.Messaging.OperatorReadsAllBoxes {
		t.Fatal("explicit operator_reads_all_boxes=false was not preserved")
	}

	// Explicit forward_copy_ttl >= ttl_seconds (not the defaulted value)
	// is clamped to ttl_seconds-1: it must be below ttl_seconds.
	f3, _ := os.CreateTemp("", "anvil-cfg-msgpriv-clamp-*.toml")
	f3.WriteString("[messaging]\nttl_seconds = 50\nforward_copy_ttl = 100\n")
	f3.Close()
	defer os.Remove(f3.Name())
	cfg, err = Load(f3.Name())
	if err != nil {
		t.Fatal(err)
	}
	if got := *cfg.Messaging.ForwardCopyTTLSeconds; got != 49 {
		t.Fatalf("explicit forward_copy_ttl=100 with ttl_seconds=50 clamped to %d, want 49", got)
	}

	// forward_peers / home_hosts round-trip verbatim from TOML.
	f4, _ := os.CreateTemp("", "anvil-cfg-msgpriv-lists-*.toml")
	f4.WriteString("[messaging]\nforward_peers = [\"" + testCompressedKey1 + "\", \"" + testCompressedKey2 + "\"]\n" +
		"home_hosts = [\"https://Example.ORG\", \"https://foo.test\"]\n")
	f4.Close()
	defer os.Remove(f4.Name())
	cfg, err = Load(f4.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Messaging.ForwardPeers) != 2 || cfg.Messaging.ForwardPeers[0] != testCompressedKey1 || cfg.Messaging.ForwardPeers[1] != testCompressedKey2 {
		t.Fatalf("forward_peers did not round-trip verbatim: %+v", cfg.Messaging.ForwardPeers)
	}
	if len(cfg.Messaging.HomeHosts) != 2 || cfg.Messaging.HomeHosts[0] != "https://Example.ORG" || cfg.Messaging.HomeHosts[1] != "https://foo.test" {
		t.Fatalf("home_hosts did not round-trip verbatim: %+v", cfg.Messaging.HomeHosts)
	}
}

// TestMessagingPrivacy_ClampAgainstSmallTTLSeconds is the interaction
// case moved out of TestMessagingDefaultsAndOverrides in config_test.go:
// forward_copy_ttl's DEFAULT (24h) clamps below an explicitly
// overridden, small ttl_seconds, exactly as an explicit forward_copy_ttl
// value would.
func TestMessagingPrivacy_ClampAgainstSmallTTLSeconds(t *testing.T) {
	f, _ := os.CreateTemp("", "anvil-cfg-msgpriv-smallttl-*.toml")
	f.WriteString("[messaging]\nttl_seconds = 60\n")
	f.Close()
	defer os.Remove(f.Name())
	cfg, err := Load(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if got := *cfg.Messaging.ForwardCopyTTLSeconds; got != 59 {
		t.Fatalf("forward_copy_ttl default+clamp against ttl_seconds=60 = %d, want 59", got)
	}
	if !*cfg.Messaging.OperatorReadsAllBoxes {
		t.Fatal("operator_reads_all_boxes default = false, want true")
	}
	if len(cfg.Messaging.ForwardPeers) != 0 || len(cfg.Messaging.HomeHosts) != 0 {
		t.Fatalf("forward_peers/home_hosts should default empty: %+v / %+v", cfg.Messaging.ForwardPeers, cfg.Messaging.HomeHosts)
	}
}

// TestMessagingPrivacy_NegativeForwardCopyTTLIsConfigError: a
// negative forward_copy_ttl used to be silently accepted and then
// behave like 0 downstream (every store-gate is `ttl > 0`), with no
// indication why. Load now refuses it outright.
func TestMessagingPrivacy_NegativeForwardCopyTTLIsConfigError(t *testing.T) {
	f, _ := os.CreateTemp("", "anvil-cfg-msgpriv-negative-*.toml")
	f.WriteString("[messaging]\nforward_copy_ttl = -1\n")
	f.Close()
	defer os.Remove(f.Name())
	if _, err := Load(f.Name()); err == nil {
		t.Fatal("expected an error for a negative forward_copy_ttl")
	}
}

// TestMessagingPrivacy_ClampRecordsAWarning: the forward_copy_ttl>=
// ttl_seconds clamp now records a warning when it actually fires,
// instead of silently reinterpreting the operator's intent (the
// previously-unannounced path to an accidental relay-only node).
func TestMessagingPrivacy_ClampRecordsAWarning(t *testing.T) {
	f, _ := os.CreateTemp("", "anvil-cfg-msgpriv-clamplog-*.toml")
	f.WriteString("[messaging]\nttl_seconds = 50\nforward_copy_ttl = 100\n")
	f.Close()
	defer os.Remove(f.Name())
	cfg, err := Load(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "forward_copy_ttl") {
		t.Fatalf("expected a warning naming forward_copy_ttl when the clamp fires, got warnings: %q", got)
	}
}

// TestMessagingPrivacy_InvalidForwardPeerIsConfigError: an entry
// that isn't a valid compressed public key in hex refuses the whole
// config at load with a clear message, rather than silently never
// matching any real peer (a quietly-useless allow-list).
func TestMessagingPrivacy_InvalidForwardPeerIsConfigError(t *testing.T) {
	f, _ := os.CreateTemp("", "anvil-cfg-msgpriv-badpeer-*.toml")
	f.WriteString("[messaging]\nforward_peers = [\"not-a-key\"]\n")
	f.Close()
	defer os.Remove(f.Name())
	_, err := Load(f.Name())
	if err == nil {
		t.Fatal("expected an error for an invalid forward_peers entry")
	}
	if !strings.Contains(err.Error(), "forward_peers") {
		t.Fatalf("expected the error to name forward_peers, got: %v", err)
	}
}
