package envelope

import (
	"encoding/hex"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// One publisher can sign with its pubkey field in any encoding of the same
// key (the pubkey is not in the signing digest). A private catalog entry that
// replaces a public one must retire it whichever encoding either used.
func TestCatalogPrivateReplacementRetiresPublicEntryAcrossKeyEncodings(t *testing.T) {
	encodings := map[string]func(*ec.PublicKey) string{
		"compressed":   func(k *ec.PublicKey) string { return hex.EncodeToString(k.Compressed()) },
		"uncompressed": func(k *ec.PublicKey) string { return hex.EncodeToString(k.Uncompressed()) },
	}
	for oldName, oldEnc := range encodings {
		for newName, newEnc := range encodings {
			t.Run(oldName+"_then_"+newName, func(t *testing.T) {
				store, err := NewStore(t.TempDir(), 3600, 65536)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				key, err := ec.NewPrivateKey()
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now().Unix()
				post := func(payload string, ts int64, private bool, enc func(*ec.PublicKey) string) *Envelope {
					env := &Envelope{Type: "data", Topic: "anvil:catalog", Payload: payload, TTL: 3600, Durable: true, Timestamp: ts, Private: private}
					env.Sign(key)
					env.Pubkey = enc(key.PubKey())
					if err := store.Ingest(env); err != nil {
						t.Fatal(err)
					}
					store.DeduplicateDurable(env)
					return env
				}
				post(`{"name":"app","content_origin":"https://old.example"}`, now-10, false, oldEnc)
				if got, _ := store.QueryPublicExactTopic("anvil:catalog", 10, 0); len(got) != 1 {
					t.Fatalf("setup: public entries = %d, want 1", len(got))
				}
				post(`{"name":"app","content_origin":"https://new.example"}`, now, true, newEnc)
				got, err := store.QueryPublicExactTopic("anvil:catalog", 10, 0)
				if err != nil || len(got) != 0 {
					t.Fatalf("public catalog entries after a private replacement = %d (err %v), want 0", len(got), err)
				}
				if all, _ := store.QueryExactTopicAll("anvil:catalog", 10); len(all) != 1 {
					t.Fatalf("stored catalog entries = %d, want only the replacement", len(all))
				}
			})
		}
	}
}
