package capbox

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
)

// randomHex returns n random bytes from crypto/rand, hex-encoded.
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("capbox: random: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// newID returns a 128-bit random box ID.
func newID() (string, error) { return randomHex(IDBytes) }

// newSecret returns a 256-bit random secret.
func newSecret() (string, error) { return randomHex(SecretBytes) }

// hashSecret is the stored form of a secret: its SHA-256.
func hashSecret(secret string) [sha256.Size]byte { return sha256.Sum256([]byte(secret)) }

func hashHex(secret string) string {
	sum := hashSecret(secret)
	return hex.EncodeToString(sum[:])
}

// dummyHash is compared against when a send names no known box, so an
// unknown ID costs the same hashing and comparison as a wrong secret.
var dummyHash = func() [sha256.Size]byte { return sha256.Sum256([]byte("capbox: no such box")) }()

var dummyHashHex = hex.EncodeToString(dummyHash[:])

// matchSecret compares presented against every secret still accepted at now,
// in constant time and without stopping early.
func matchSecret(presented [sha256.Size]byte, secrets []secretEntry, now int64) bool {
	return matchSecretWithHook(presented, secrets, now, nil)
}

func matchSecretWithHook(presented [sha256.Size]byte, secrets []secretEntry, now int64, compared func()) bool {
	matched := 0
	for i := 0; i < maxSecretsPerBox; i++ {
		entry := secretEntry{Hash: dummyHashHex, ValidUntil: now}
		present := 0
		if i < len(secrets) {
			entry = secrets[i]
			present = 1
		}
		stored, err := hex.DecodeString(entry.Hash)
		if err != nil || len(stored) != sha256.Size {
			stored = dummyHash[:]
		}
		if compared != nil {
			compared()
		}
		eq := subtle.ConstantTimeCompare(presented[:], stored)
		valid := present
		if entry.ValidUntil != 0 && now >= entry.ValidUntil {
			valid = 0
		}
		matched |= eq & valid
	}
	return matched == 1
}

// pruneSecrets drops only secrets whose promised grace window has ended.
func pruneSecrets(secrets []secretEntry, now int64) []secretEntry {
	kept := secrets[:0:0]
	for _, entry := range secrets {
		if entry.ValidUntil == 0 || now < entry.ValidUntil {
			kept = append(kept, entry)
		}
	}
	return kept
}
