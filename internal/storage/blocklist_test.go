package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/util"
)

func TestHashBlocklistPersistsWithPrivateMode(t *testing.T) {
	s, _ := newTestStore(t, nil)
	hash := sha256.Sum256([]byte("persistently blocked"))
	hashHex := hex.EncodeToString(hash[:])
	if err := s.BlockHash(hashHex); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Options().Dir, blocklistFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("blocklist mode = %o, want 600", got)
	}
	opts := s.Options()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if !restarted.IsHashBlocked(hashHex) {
		t.Fatal("blocked hash was not loaded after restart")
	}
	if err := restarted.UnblockHash(hashHex); err != nil {
		t.Fatal(err)
	}
	if restarted.IsHashBlocked(hashHex) || len(restarted.BlockedHashes()) != 0 {
		t.Fatal("unblocked hash remained in memory")
	}
}

func TestHashBlocklistCommitRecheckSharesCommitLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	s, _ := newTestStore(t, func(opts *Options) {
		opts.BeforeCommit = func() {
			once.Do(func() { close(entered) })
			<-release
		}
	})
	data := []byte("blocked between hash and commit")
	hash := sha256.Sum256(data)
	hashHex := hex.EncodeToString(hash[:])
	reservation, err := s.Reserve(int64(len(data)), 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	putErr := make(chan error, 1)
	go func() {
		_, err := s.Put(reservation.ID, bytes.NewReader(data), PutMeta{RetentionMinutes: 60})
		putErr <- err
	}()
	<-entered
	if err := s.BlockHash(hashHex); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-putErr; !errors.Is(err, ErrHashBlocked) {
		t.Fatalf("paused PUT = %v, want ErrHashBlocked", err)
	}
	if status := s.Status(); status.Used != 0 || status.Reserved != 0 || status.FileCount != 0 {
		t.Fatalf("blocked commit left storage: %+v", status)
	}
	entries, err := filepath.Glob(filepath.Join(s.Options().Dir, objectsDirName, "*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("blocked commit left object files: %v, %v", entries, err)
	}
}

func TestHashBlocklistMissingAndCorruptBoot(t *testing.T) {
	s, _ := newTestStore(t, nil)
	obj := putBytes(t, s, []byte("readable through corrupt blocklist"), "02aa")
	opts := s.Options()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(opts.Dir, blocklistFileName)
	if err := os.WriteFile(path, []byte("not-a-sha256\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt, err := Open(opts)
	if err != nil {
		t.Fatalf("corrupt blocklist stopped storage boot: %v", err)
	}
	t.Cleanup(func() { _ = corrupt.Close() })
	if corrupt.BlocklistHealth() == nil || !errors.Is(corrupt.CheckHashAllowed(""), ErrBlocklistUnavailable) {
		t.Fatalf("corrupt blocklist health=%v upload check=%v", corrupt.BlocklistHealth(), corrupt.CheckHashAllowed(""))
	}
	if got, ok, err := corrupt.Get(obj.ID); err != nil || !ok || got.Hash != obj.Hash {
		t.Fatalf("corrupt blocklist broke reads: %+v ok=%v err=%v", got, ok, err)
	}

	missingOpts := testOptions(filepath.Join(t.TempDir(), DirName), &testClock{now: time.Unix(1_800_000_000, 0)})
	missing, err := Open(missingOpts)
	if err != nil {
		t.Fatalf("missing blocklist boot: %v", err)
	}
	t.Cleanup(func() { _ = missing.Close() })
	if err := missing.CheckHashAllowed(""); err != nil || len(missing.BlockedHashes()) != 0 {
		t.Fatalf("missing blocklist is not empty and healthy: hashes=%v err=%v", missing.BlockedHashes(), err)
	}

	if runtime.GOOS != "windows" {
		unreadableOpts := testOptions(filepath.Join(t.TempDir(), DirName), &testClock{now: time.Unix(1_800_000_000, 0)})
		seed, err := Open(unreadableOpts)
		if err != nil {
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		unreadablePath := filepath.Join(unreadableOpts.Dir, blocklistFileName)
		if err := os.WriteFile(unreadablePath, []byte(hex.EncodeToString(make([]byte, 32))+"\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		unreadable, err := Open(unreadableOpts)
		if err != nil {
			t.Fatalf("unreadable blocklist stopped storage boot: %v", err)
		}
		t.Cleanup(func() { _ = unreadable.Close() })
		if unreadable.BlocklistHealth() == nil || !errors.Is(unreadable.CheckHashAllowed(""), ErrBlocklistUnavailable) {
			t.Fatalf("unreadable blocklist did not fail closed: health=%v check=%v", unreadable.BlocklistHealth(), unreadable.CheckHashAllowed(""))
		}
	}
}

func TestValidateUHRPAdvertFieldsRejectsEveryMismatchedIdentityField(t *testing.T) {
	host := bytes.Repeat([]byte{1}, 33)
	hash := bytes.Repeat([]byte{2}, 32)
	fields := [][]byte{host, hash, []byte("https://host.invalid/cdn/object"), util.VarInt(10).Bytes(), util.VarInt(7).Bytes()}
	tag := "object_identifier_aa"
	if _, err := ValidateUHRPAdvertFields(fields, []string{tag}, host, hash, string(fields[2]), 7, tag); err != nil {
		t.Fatalf("canonical fields: %v", err)
	}
	for name, mutate := range map[string]func([][]byte, []string) ([][]byte, []string){
		"host": func(f [][]byte, tags []string) ([][]byte, []string) {
			f[0] = bytes.Repeat([]byte{3}, 33)
			return f, tags
		},
		"hash": func(f [][]byte, tags []string) ([][]byte, []string) {
			f[1] = bytes.Repeat([]byte{4}, 32)
			return f, tags
		},
		"url": func(f [][]byte, tags []string) ([][]byte, []string) {
			f[2] = []byte("https://other.invalid/cdn/object")
			return f, tags
		},
		"size": func(f [][]byte, tags []string) ([][]byte, []string) { f[4] = util.VarInt(8).Bytes(); return f, tags },
		"tag":  func(f [][]byte, _ []string) ([][]byte, []string) { return f, []string{"object_identifier_bb"} },
	} {
		t.Run(name, func(t *testing.T) {
			copyFields := make([][]byte, len(fields))
			for i := range fields {
				copyFields[i] = append([]byte(nil), fields[i]...)
			}
			changed, tags := mutate(copyFields, []string{tag})
			if _, err := ValidateUHRPAdvertFields(changed, tags, host, hash, string(fields[2]), 7, tag); err == nil {
				t.Fatal("mismatched advert fields were accepted")
			}
		})
	}
}
