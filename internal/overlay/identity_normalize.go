package overlay

import (
	"encoding/hex"
	"fmt"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func normalizeDirectoryIdentity(identity string) string {
	identity = strings.ToLower(strings.TrimSpace(identity))
	encoded, err := hex.DecodeString(identity)
	if err != nil {
		return identity
	}
	publicKey, err := ec.ParsePubKey(encoded)
	if err != nil {
		return identity
	}
	return fmt.Sprintf("%x", publicKey.Compressed())
}
