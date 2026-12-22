package sidecar

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
	return &Secrets{path: filepath.Join(dataDir, legacySecretsName)}
}

func (s *Secrets) Ensure(name string) (string, error) {
	return LocalSecret(filepath.Dir(s.path), name, false)
}

func (s *Secrets) Rotate(name string) (string, error) {
	return LocalSecret(filepath.Dir(s.path), name, true)
}

func (s *Secrets) Secret(name string) (string, bool) {
	all, err := s.read()
	return all[name].Key, err == nil && all[name].Key != ""
}

func (s *Secrets) forEntry(entry Entry) (string, bool) {
	all, err := s.read()
	key := all[entry.Name]
	return key.Key, err == nil && key.matches(entry)
}

func (s *Secrets) read() (map[string]credential, error) {
	all, _, err := s.readStamped()
	return all, err
}

func (s *Secrets) readStamped() (map[string]credential, fileStamp, error) {
	state, stamp, err := readState(filepath.Join(filepath.Dir(s.path), stateFileName))
	return state.Keys, stamp, err
}

func (s *Secrets) readLegacy() (map[string]credential, fileStamp, error) {
	all := make(map[string]credential)
	stamp, err := readJSON(s.path, &all, true)
	if err != nil || !validCredentials(all) {
		return nil, stamp, errSecrets
	}
	return all, stamp, nil
}

func validCredentials(all map[string]credential) bool {
	if all == nil || len(all) > maxEntries {
		return false
	}
	for name, key := range all {
		if !ValidName(name) || !validHexToken(key.Key, 32) ||
			key.Instance != "" && !validHexToken(key.Instance, 16) {
			return false
		}
	}
	return true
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
