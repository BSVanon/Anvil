package identitybundle

import (
	"bytes"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestSealOpenBundle(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer WipePrivateKey(key)
	wif := []byte(key.Wif())
	defer Wipe(wif)
	payload := &Payload{
		Version: PayloadVersion, Node: "a", Mode: "standard",
		IdentityPub: key.PubKey().ToDERHex(), IdentityWIF: wif,
		Files: []File{
			{Path: EnvPath("a"), Mode: 0600, Contents: BuildEnv(EnvValues{WIF: wif})},
			{Path: ConfigPath("a"), Mode: 0644, Contents: []byte("[node]\nmode = \"standard\"\n")},
		},
	}
	defer WipePayload(payload)
	pass := []byte("test passphrase")
	defer Wipe(pass)
	sealed, err := Seal(payload, pass)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Open(sealed, pass)
	if err != nil {
		t.Fatal(err)
	}
	defer WipePayload(opened)
	if opened.IdentityPub != payload.IdentityPub || !bytes.Equal(opened.IdentityWIF, wif) ||
		len(opened.Files) != 2 || !bytes.Equal(opened.Files[0].Contents, payload.Files[0].Contents) {
		t.Fatal("opened bundle differs from its payload")
	}
	if _, err := Open(sealed, []byte("wrong passphrase")); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("wrong passphrase error = %v", err)
	}
	sealed[0] ^= 1
	if _, err := Open(sealed, pass); err == nil || !strings.Contains(err.Error(), "bad magic") {
		t.Fatalf("malformed header error = %v", err)
	}
}
