package sidecar

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
)

// If the credential file was unreadable at removal, retire any key found
// under that name on the next successful reconciliation.
const unknownRetiredKey = "*"

type retiredKeys map[string]string

func (keys retiredKeys) contains(name, key string) bool {
	digest := keys[name]
	return key != "" && (digest == unknownRetiredKey || digest != "" && digest == keyDigest(key))
}

func keyDigest(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}

func (s *Secrets) retirementsPath() string {
	return filepath.Join(filepath.Dir(s.path), "sidecars.json.retired-keys")
}

func (s *Secrets) hasRetirements() bool {
	_, err := os.Lstat(s.retirementsPath())
	return !errors.Is(err, os.ErrNotExist)
}

func (s *Secrets) readRetirements() (retiredKeys, error) {
	retired := make(retiredKeys)
	if _, err := readJSON(s.retirementsPath(), &retired, true); err != nil || retired == nil || len(retired) > maxEntries {
		return nil, errSecrets
	}
	for name, digest := range retired {
		if !ValidName(name) || digest != unknownRetiredKey && !validHexToken(digest, sha256.Size) {
			return nil, errSecrets
		}
	}
	return retired, nil
}

// The registry lock serializes this with reconciliation and local rotation.
// Persist before the registry rename so a crash cannot expose a removed key.
func (s *Secrets) recordRetirement(name string) error {
	retired, err := s.readRetirements()
	if err != nil {
		return err
	}
	keys, err := s.read()
	if err != nil {
		retired[name] = unknownRetiredKey
	} else if key := keys[name].Key; key != "" {
		retired[name] = keyDigest(key)
	} else {
		return nil
	}
	if len(retired) > maxEntries || writeJSON(s.retirementsPath(), retired) != nil {
		return errSecrets
	}
	return nil
}
