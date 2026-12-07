package storage

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const blocklistFileName = "hash-blocklist"

// BlocklistRepairText is the fixed sentence ErrBlocklistRepair carries; the
// admin API writes it verbatim as a public answer.
const BlocklistRepairText = "the storage hash blocklist file could not be read at boot; fix or remove the file and restart the node, then block or unblock"

var (
	ErrHashBlocked          = errors.New("the content hash is blocked")
	ErrBlocklistUnavailable = errors.New("the storage hash blocklist is unavailable")
	// ErrInvalidHash is a hash that is not 64 hex digits of a SHA-256.
	ErrInvalidHash = errors.New("invalid SHA-256 hash")
	// ErrBlocklistRepair refuses a block or unblock while the boot load failed:
	// a write now would replace the unread file and lose its entries.
	ErrBlocklistRepair = errors.New(BlocklistRepairText)
)

func normalizeHash(hash string) (string, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 {
		return "", ErrInvalidHash
	}
	return hash, nil
}

func (s *Store) loadBlocklist() error {
	path := filepath.Join(s.opts.Dir, blocklistFileName)
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open storage hash blocklist: %w", err)
	}
	defer file.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("protect storage hash blocklist: %w", err)
	}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		hash, err := normalizeHash(scanner.Text())
		if err != nil {
			return fmt.Errorf("read storage hash blocklist: %w", err)
		}
		s.blocked[hash] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read storage hash blocklist: %w", err)
	}
	return nil
}

func (s *Store) IsHashBlocked(hash string) bool {
	hash, err := normalizeHash(hash)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, blocked := s.blocked[hash]
	return blocked
}

// CheckHashAllowed fails closed when the blocklist could not be loaded. An
// empty hash checks only that uploads and pulls may proceed.
func (s *Store) CheckHashAllowed(hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocklistErr != nil {
		return fmt.Errorf("%w: %v", ErrBlocklistUnavailable, s.blocklistErr)
	}
	if hash == "" {
		return nil
	}
	normalized, err := normalizeHash(hash)
	if err != nil {
		return err
	}
	if _, blocked := s.blocked[normalized]; blocked {
		return ErrHashBlocked
	}
	return nil
}

// BlocklistHealth reports the boot-time load error without exposing it to
// public routes. Reads and takedowns remain available when it is non-nil.
func (s *Store) BlocklistHealth() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blocklistErr
}

func (s *Store) BlockHash(hash string) error {
	hash, err := normalizeHash(hash)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocklistErr != nil {
		return ErrBlocklistRepair
	}
	_, existed := s.blocked[hash]
	s.blocked[hash] = struct{}{}
	if err := s.writeBlocklistLocked(); err != nil {
		if !existed {
			delete(s.blocked, hash)
		}
		return err
	}
	s.blocklistErr = nil
	return nil
}

func (s *Store) UnblockHash(hash string) error {
	hash, err := normalizeHash(hash)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocklistErr != nil {
		return ErrBlocklistRepair
	}
	_, existed := s.blocked[hash]
	delete(s.blocked, hash)
	if err := s.writeBlocklistLocked(); err != nil {
		if existed {
			s.blocked[hash] = struct{}{}
		}
		return err
	}
	s.blocklistErr = nil
	return nil
}

func (s *Store) BlockedHashes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	hashes := make([]string, 0, len(s.blocked))
	for hash := range s.blocked {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	return hashes
}

// ObjectsByHash returns every record for hash, including expired or already
// marked records, so block --delete can finish every local copy.
func (s *Store) ObjectsByHash(hash string) ([]Object, error) {
	hash, err := normalizeHash(hash)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	iter := s.db.NewIterator(nil, nil)
	defer iter.Release()
	prefix := string(hashPrefix(hash))
	var objects []Object
	for ok := iter.Seek([]byte(prefix)); ok && strings.HasPrefix(string(iter.Key()), prefix); ok = iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), prefix)
		obj, found, err := s.getObject(id)
		if err != nil {
			return nil, err
		}
		if found {
			objects = append(objects, obj)
		}
	}
	return objects, iter.Error()
}

func (s *Store) writeBlocklistLocked() error {
	path := filepath.Join(s.opts.Dir, blocklistFileName)
	temp, err := os.CreateTemp(s.opts.Dir, ".hash-blocklist-*")
	if err != nil {
		return fmt.Errorf("create storage hash blocklist: %w", err)
	}
	tempPath := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(0o600); err != nil {
		return err
	}
	for _, hash := range s.blockedHashesLocked() {
		if _, err := fmt.Fprintln(temp, hash); err != nil {
			return err
		}
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	keep = true
	syncDir(s.opts.Dir)
	return nil
}

func (s *Store) blockedHashesLocked() []string {
	hashes := make([]string, 0, len(s.blocked))
	for hash := range s.blocked {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	return hashes
}
