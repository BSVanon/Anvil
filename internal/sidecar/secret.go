package sidecar

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const maxSidecarFileBytes = 64 << 10

var errSecrets = errors.New("sidecar secrets unavailable")

type Secrets struct {
	path     string
	snapshot secretSnapshot
}

// Legacy registrations can use a bare key. New registrations store the key
// with its instance. A reissued legacy key can record its status without an
// instance when the registration has none yet.
type credential struct {
	Key      string `json:"key"`
	Instance string `json:"instance"`
	Reissued bool   `json:"reissued,omitempty"`
}

func (c *credential) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &c.Key)
	}
	type record credential
	return json.Unmarshal(data, (*record)(c))
}

func (c credential) MarshalJSON() ([]byte, error) {
	if c.Instance == "" && !c.Reissued {
		return json.Marshal(c.Key)
	}
	type record credential
	return json.Marshal(record(c))
}

func (c credential) matches(entry Entry) bool {
	return c.Key != "" && (c.Instance == entry.instance || c.Instance == "" && !entry.credentialBound)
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
	err := s.update(func(all map[string]credential) (bool, error) {
		previous := all[name]
		secret = previous.Key
		if secret != "" && !rotate {
			return false, nil
		}
		var err error
		secret, err = randomHex(32)
		previous.Key = secret
		all[name] = previous
		return true, err
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

func (s *Secrets) Secret(name string) (string, bool) {
	all, err := s.read()
	return all[name].Key, err == nil && all[name].Key != ""
}

func (s *Secrets) forEntry(entry Entry) (string, bool) {
	retired, retirementErr := s.readRetirements()
	all, err := s.read()
	key := all[entry.Name]
	if retirementErr != nil || err != nil || !key.matches(entry) || retired.contains(entry.Name, key.Key) {
		return "", false
	}
	return key.Key, true
}

func (s *Secrets) read() (map[string]credential, error) {
	all, _, err := s.readStamped()
	return all, err
}

func (s *Secrets) readStamped() (map[string]credential, fileStamp, error) {
	all := make(map[string]credential)
	stamp, err := readJSON(s.path, &all, true)
	if err != nil || all == nil || len(all) > maxEntries {
		return nil, stamp, errSecrets
	}
	for name, key := range all {
		if !namePattern.MatchString(name) || !validHexToken(key.Key, 32) ||
			key.Instance != "" && !validHexToken(key.Instance, 16) {
			return nil, stamp, errSecrets
		}
	}
	return all, stamp, nil
}

func (s *Secrets) update(change func(map[string]credential) (bool, error)) error {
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

func secretsNeedUpdate(entries []Entry, all map[string]credential, intent keyIntent, retired retiredKeys) bool {
	if len(entries) != len(all) {
		return true
	}
	for _, entry := range entries {
		key := all[entry.Name]
		if !key.matches(entry) || retired.contains(entry.Name, key.Key) ||
			entry.Name == intent.Name && (key.Key != intent.Secret || key.Instance != intent.Instance) {
			return true
		}
	}
	return false
}

func (s *Secrets) reconcile(ctx context.Context, entries []Entry, registryLocked bool, intent keyIntent, retired retiredKeys) error {
	all, err := s.read()
	if err != nil || len(retired) == 0 && !secretsNeedUpdate(entries, all, intent, retired) {
		return err
	}
	if !registryLocked {
		return errLockRequired
	}
	err = withSidecarLock(ctx, s.path, true, func(bool) error {
		if err := s.reconcileLocked(entries, intent, retired); err != nil {
			return err
		}
		if len(retired) != 0 {
			return os.Remove(s.retirementsPath())
		}
		return nil
	})
	if err != nil {
		return errSecrets
	}
	return nil
}

// reconcileLocked installs the intent key or reissues any key whose instance
// cannot be confirmed. The key and its instance are written atomically.
func (s *Secrets) reconcileLocked(entries []Entry, intent keyIntent, retired retiredKeys) error {
	all, err := s.read()
	if err != nil || !secretsNeedUpdate(entries, all, intent, retired) {
		return err
	}
	next := make(map[string]credential, len(entries))
	for _, entry := range entries {
		key := all[entry.Name]
		wasRetired := retired.contains(entry.Name, key.Key)
		if entry.Name == intent.Name {
			if retired[entry.Name] == keyDigest(intent.Secret) || wasRetired && key.Key == intent.Secret {
				return errSecrets
			}
			key = credential{Key: intent.Secret, Instance: intent.Instance, Reissued: wasRetired}
		} else if !key.matches(entry) || wasRetired {
			key = credential{Reissued: wasRetired || entry.credentialBound || key.Key != "" || entry.edit != ""}
			if key.Reissued {
				key.Instance = entry.instance
			}
			key.Key, err = randomHex(32)
			if err != nil {
				return errSecrets
			}
		}
		next[entry.Name] = key
	}
	if err := writeJSON(s.path, next); err != nil {
		return errSecrets
	}
	return nil
}

func validHexToken(value string, size int) bool {
	if len(value) != 2*size {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func randomHex(size int) (string, error) {
	data := make([]byte, size)
	_, err := io.ReadFull(rand.Reader, data)
	if err != nil {
		return "", errors.New("sidecar randomness unavailable")
	}
	return hex.EncodeToString(data), nil
}
