package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestPublishTopicsValidation(t *testing.T) {
	valid := []byte("[node]\npublic_url = \"https://node.example\"\n[overlay]\npublish_topics = [\"tm_alpha\", \"ls_alpha\"]\n")
	cfg, err := Parse(valid)
	if err != nil {
		t.Fatalf("Parse(valid): %v", err)
	}
	if got, want := strings.Join(cfg.Overlay.PublishTopics, ","), "tm_alpha,ls_alpha"; got != want {
		t.Fatalf("publish_topics = %q, want %q", got, want)
	}

	for name, raw := range map[string][]byte{
		"missing public URL":   []byte("[overlay]\npublish_topics = [\"tm_alpha\"]\n"),
		"non-HTTPS public URL": []byte("[node]\npublic_url = \"http://node.example\"\n[overlay]\npublish_topics = [\"tm_alpha\"]\n"),
		"malformed topic":      []byte("[node]\npublic_url = \"https://node.example\"\n[overlay]\npublish_topics = [\"topic\"]\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(raw); err == nil {
				t.Fatal("Parse accepted invalid publish_topics configuration")
			}
		})
	}
}

func TestLoadBytesWarnsWhenPublicationDeliveryIsOld(t *testing.T) {
	dir := t.TempDir()
	firstSeen := time.Now().Add(-2 * time.Hour)
	ledger, err := publication.Open(dir, nil, func() time.Time { return firstSeen })
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{0x51}), Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	beefBytes, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Add(overlay.TaggedBEEF{Beef: beefBytes, Topics: []string{"tm_ship"}}, overlay.ProtocolSHIP, []string{"https://tracker.invalid"}); err != nil {
		t.Fatal(err)
	}
	raw := []byte("[node]\ndata_dir = \"" + dir + "\"\npublic_url = \"https://node.invalid\"\n[overlay]\nbuiltin_topics = []\npublish_topics = [\"tm_later\"]\n")
	cfg, err := LoadBytes(raw, dir+"/anvil.toml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cfg.Warnings, "\n"), "pending for more than one hour") {
		t.Fatalf("warnings = %q, want pending publication delivery", cfg.Warnings)
	}
}

func TestPublishTopicsWarnWhenNameIsNotHosted(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/anvil.toml"
	raw := "[node]\ndata_dir = \"" + dir + "\"\npublic_url = \"https://node.example\"\n[overlay]\nbuiltin_topics = []\npublish_topics = [\"tm_later\"]\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cfg.Warnings, "\n"), "tm_later") {
		t.Fatalf("warnings = %q, want missing published name", cfg.Warnings)
	}
}
