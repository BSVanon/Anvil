package identitybundle

import (
	"errors"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// OpenKey validates the export and releases its decrypted settings immediately.
// The caller owns the returned key and should defer WipePrivateKey.
func OpenKey(raw, passphrase []byte) (*ec.PrivateKey, error) {
	payload, err := Open(raw, passphrase)
	if err != nil {
		return nil, errors.New("invalid identity bundle")
	}
	defer WipePayload(payload)
	key, err := ec.PrivateKeyFromWif(string(payload.IdentityWIF))
	if err != nil {
		return nil, errors.New("invalid identity bundle")
	}
	return key, nil
}

// WipePrivateKey clears the scalar storage exposed by the SDK key.
func WipePrivateKey(key *ec.PrivateKey) {
	if key != nil && key.D != nil {
		clear(key.D.Bits())
		*key = ec.PrivateKey{}
	}
}
