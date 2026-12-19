package sidecar

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
)

const maxSidecarFileBytes = 64 << 10

var errSecrets = errors.New("sidecar secrets unavailable")

type Secrets struct {
	path     string
	snapshot secretSnapshot
}

func NewSecrets(dataDir string) *Secrets {
	return &Secrets{path: filepath.Join(dataDir, "sidecar-secrets.json")}
}

// Ensure returns the existing or newly generated lowercase hex secret.
func (s *Secrets) Ensure(name string) (string, error) {
	return s.generate(name, false)
}

// Rotate replaces the existing secret, or creates one if absent.
func (s *Secrets) Rotate(name string) (string, error) {
	return s.generate(name, true)
}

func (s *Secrets) generate(name string, rotate bool) (string, error) {
	if !namePattern.MatchString(name) {
		return "", errors.New("invalid sidecar name")
	}
	var secret string
	err := s.update(func(all map[string]string) (bool, error) {
		secret = all[name]
		if secret != "" && !rotate {
			return false, nil
		}
		var err error
		secret, err = randomHex(32)
		all[name] = secret
		return true, err
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

func (s *Secrets) Secret(name string) (string, bool) {
	all, err := s.read()
	return all[name], err == nil && all[name] != ""
}

func (s *Secrets) read() (map[string]string, error) {
	all := make(map[string]string)
	if _, err := readJSON(s.path, &all, true); err != nil || all == nil || len(all) > maxEntries {
		return nil, errSecrets
	}
	for name, secret := range all {
		decoded, err := hex.DecodeString(secret)
		if !namePattern.MatchString(name) || err != nil || len(decoded) != 32 || hex.EncodeToString(decoded) != secret {
			return nil, errSecrets
		}
	}
	return all, nil
}

func (s *Secrets) update(change func(map[string]string) (bool, error)) error {
	err := withSidecarLock(context.Background(), s.path, true, func(bool) error {
		all, err := s.read()
		if err != nil {
			return err
		}
		changed, err := change(all)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if len(all) > maxEntries {
			return errSecrets
		}
		return writeJSON(s.path, all)
	})
	if err != nil {
		return errSecrets
	}
	return nil
}

func secretsNeedUpdate(entries []Entry, all map[string]string) bool {
	if len(entries) != len(all) {
		return true
	}
	for _, entry := range entries {
		if all[entry.Name] == "" {
			return true
		}
	}
	return false
}

func (s *Secrets) reconcile(ctx context.Context, entries []Entry, registryLocked bool) error {
	all, err := s.read()
	if err != nil || !secretsNeedUpdate(entries, all) {
		return err
	}
	if !registryLocked {
		return errLockRequired
	}
	err = withSidecarLock(ctx, s.path, true, func(bool) error {
		return s.reconcileLocked(entries)
	})
	if err != nil {
		return errSecrets
	}
	return nil
}

// reconcileLocked keeps the existing key for each retained name and updates
// the file only when something changed.
func (s *Secrets) reconcileLocked(entries []Entry) error {
	all, err := s.read()
	if err != nil || !secretsNeedUpdate(entries, all) {
		return err
	}
	next := make(map[string]string, len(entries))
	for _, entry := range entries {
		secret := all[entry.Name]
		if secret == "" {
			secret, err = randomHex(32)
			if err != nil {
				return errSecrets
			}
		}
		next[entry.Name] = secret
	}
	if err := writeJSON(s.path, next); err != nil {
		return errSecrets
	}
	return nil
}

func randomHex(size int) (string, error) {
	data := make([]byte, size)
	_, err := io.ReadFull(rand.Reader, data)
	if err != nil {
		return "", errors.New("sidecar randomness unavailable")
	}
	return hex.EncodeToString(data), nil
}
