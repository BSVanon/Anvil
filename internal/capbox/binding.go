package capbox

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	bindingKeyFileSuffix = ".binding-key"
	bindingKeyVersion    = byte(1)
	bindingKeyBytes      = 32
)

// boundKeyDigest is an HMAC over the domain, queue ID and compressed key. The
// HMAC key lives beside the database, never in it.
func (s *Store) boundKeyDigest(id string, compressedKey []byte, create bool) (string, error) {
	key, err := s.loadBindingKey(create)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(boundHashDomain + id + "\n"))
	_, _ = mac.Write(compressedKey)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// loadBindingKey reads the key for every bound send, so removal or an unsafe
// mode fails closed even after the key has previously been used. It creates a
// key only for the first binding, and only when no stored binding already
// depends on a missing key.
func (s *Store) loadBindingKey(create bool) ([]byte, error) {
	s.bindingKeyMu.Lock()
	defer s.bindingKeyMu.Unlock()
	key, err := readBindingKey(s.bindingKeyPath)
	if err == nil || !errors.Is(err, fs.ErrNotExist) || !create {
		return key, err
	}
	bound, err := s.hasStoredBinding()
	if err != nil {
		return nil, err
	}
	if bound {
		return nil, errors.New("capbox: binding key missing while bindings exist")
	}
	key = make([]byte, bindingKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("capbox: create binding key: %w", err)
	}
	raw := append([]byte{bindingKeyVersion}, key...)
	f, err := os.OpenFile(s.bindingKeyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("capbox: create binding key: %w", err)
	}
	n, writeErr := f.Write(raw)
	if writeErr == nil && n != len(raw) {
		writeErr = errors.New("short write")
	}
	if writeErr == nil {
		writeErr = f.Chmod(0o600)
	}
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return nil, fmt.Errorf("capbox: write binding key: %w", writeErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("capbox: close binding key: %w", closeErr)
	}
	return key, nil
}

func readBindingKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("capbox: binding key file must be a regular file with mode 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) != 1+bindingKeyBytes || raw[0] != bindingKeyVersion {
		return nil, errors.New("capbox: unsupported binding key file")
	}
	return append([]byte(nil), raw[1:]...), nil
}

func (s *Store) hasStoredBinding() (bool, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixBox)), nil)
	defer iter.Release()
	for iter.Next() {
		var rec record
		if err := json.Unmarshal(iter.Value(), &rec); err != nil {
			return false, fmt.Errorf("decode capbox record while checking bindings: %w", err)
		}
		if rec.BoundKeyHash != "" {
			return true, nil
		}
	}
	return false, iter.Error()
}
