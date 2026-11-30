package api

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// The record file starts with an eight-byte magic/version header. Every
// 48-byte record is txid(32), accepted-at Unix seconds(8), acceptance tip(4),
// then CRC-32C(4) over the preceding 44 bytes.
const (
	directPaymentReplayStoreDir   = "direct-payment-replays"
	directPaymentReplayFileName   = "records"
	directPaymentReplayTempName   = "records.tmp"
	directPaymentReplayHeaderSize = 8
	directPaymentReplayRecordSize = chainhash.HashSize + 8 + 4 + 4
)

var directPaymentReplayMagic = [directPaymentReplayHeaderSize]byte{'A', 'N', 'V', 'R', 'P', 'L', 'Y', 1}
var directPaymentReplayCRC = crc32.MakeTable(crc32.Castagnoli)

var errDirectPaymentReplayStoreUnavailable = errors.New("direct-payment replay store unavailable")
var errDirectPaymentReplayNewerVersion = errors.New("direct-payment replay record was written by a newer release")

type paymentReplayLoadResult struct {
	records       []persistedPaymentReplay
	skipped       uint64
	damagedHeader bool
}

type persistedPaymentReplay struct {
	txid       chainhash.Hash
	acceptedAt time.Time
	headerTip  uint32
}

// directPaymentReplayStore owns one append-only record file. The token is the
// append lock; closing it is deliberately avoided so blocked writers can wake
// through closing without risking a send-on-closed-channel on unlock.
type directPaymentReplayStore struct {
	dir      string
	path     string
	tempPath string

	appendToken chan struct{}
	closing     chan struct{}
	closeOnce   sync.Once
	maintenance atomic.Uint32
	fileMu      sync.RWMutex
	file        *os.File
	closed      bool
	metaMu      sync.Mutex
	dirty       bool
	rewritten   uint64
	loaded      bool
	ops         directPaymentReplayFileOps

	// appendWriter is injectable for failure and latency tests. It is read only
	// while appendToken is held.
	appendWriter func(*os.File, []byte) error
	beforeFinal  func()
	beforeRename func()
}

func openDirectPaymentReplayStore(dataDir string, now time.Time) (*directPaymentReplayStore, []persistedPaymentReplay, uint64, error) {
	store, result, err := openDirectPaymentReplayStoreWithOps(dataDir, now, nil)
	if err == nil {
		info, statErr := store.ops.stat(store.currentFile())
		if statErr != nil {
			err = statErr
		} else if info.Size() == 0 {
			empty := paymentReplaySnapshot{}
			err = store.rewrite(empty, func(uint64) paymentReplaySnapshot { return empty })
		}
	}
	return store, result.records, result.skipped, err
}

func openDirectPaymentReplayStoreWithOps(dataDir string, now time.Time, injected *directPaymentReplayFileOps) (*directPaymentReplayStore, paymentReplayLoadResult, error) {
	dir := filepath.Join(dataDir, directPaymentReplayStoreDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, paymentReplayLoadResult{}, fmt.Errorf("create the direct-payment replay directory: %w", err)
	}
	s := &directPaymentReplayStore{
		dir: dir, path: filepath.Join(dir, directPaymentReplayFileName),
		tempPath:    filepath.Join(dir, directPaymentReplayTempName),
		appendToken: make(chan struct{}, 1), closing: make(chan struct{}),
		ops: normalizedPaymentReplayFileOps(injected),
	}
	s.appendToken <- struct{}{}
	if err := s.cleanupReplayTemp(); err != nil {
		return nil, paymentReplayLoadResult{}, err
	}
	file, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, paymentReplayLoadResult{}, fmt.Errorf("open the direct-payment replay record: %w", err)
	}
	s.file = file
	result, err := s.load(now)
	if err != nil {
		return s, paymentReplayLoadResult{}, err
	}
	return s, result, nil
}

func (s *directPaymentReplayStore) load(now time.Time) (paymentReplayLoadResult, error) {
	file := s.currentFile()
	if file == nil {
		return paymentReplayLoadResult{}, errDirectPaymentReplayStoreUnavailable
	}
	info, err := s.ops.stat(file)
	if err != nil {
		return paymentReplayLoadResult{}, fmt.Errorf("inspect the direct-payment replay record: %w", err)
	}
	if info.Size() == 0 {
		s.markLoaded()
		return paymentReplayLoadResult{}, nil
	}
	var header [directPaymentReplayHeaderSize]byte
	headerBytes := int64(directPaymentReplayHeaderSize)
	if info.Size() < headerBytes {
		headerBytes = info.Size()
	}
	if _, err := s.ops.readAt(file, header[:headerBytes], 0); err != nil {
		return paymentReplayLoadResult{}, fmt.Errorf("read the direct-payment replay header: %w", err)
	}
	damaged := info.Size() < directPaymentReplayHeaderSize
	if !damaged && bytes.Equal(header[:directPaymentReplayHeaderSize-1], directPaymentReplayMagic[:directPaymentReplayHeaderSize-1]) {
		switch header[directPaymentReplayHeaderSize-1] {
		case directPaymentReplayMagic[directPaymentReplayHeaderSize-1]:
		case 0:
			damaged = true
		default:
			return paymentReplayLoadResult{}, fmt.Errorf("%w (version %d)", errDirectPaymentReplayNewerVersion, header[directPaymentReplayHeaderSize-1])
		}
	} else if !damaged {
		damaged = true
	}
	byTxID := make(map[chainhash.Hash]persistedPaymentReplay)
	var skipped uint64
	var raw [directPaymentReplayRecordSize]byte
	for offset := int64(directPaymentReplayHeaderSize); offset+directPaymentReplayRecordSize <= info.Size(); offset += directPaymentReplayRecordSize {
		if _, err := s.ops.readAt(file, raw[:], offset); err != nil {
			return paymentReplayLoadResult{}, fmt.Errorf("read a direct-payment replay record: %w", err)
		}
		record, ok := decodePaymentReplayRecord(raw[:], now)
		if !ok {
			skipped++
			continue
		}
		if previous, exists := byTxID[record.txid]; !exists || previous.acceptedAt.Before(record.acceptedAt) {
			byTxID[record.txid] = record
		}
	}
	if damaged && info.Size() >= directPaymentReplayHeaderSize && (info.Size()-directPaymentReplayHeaderSize)%directPaymentReplayRecordSize != 0 {
		skipped++
	}
	records := make([]persistedPaymentReplay, 0, len(byTxID))
	for _, record := range byTxID {
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].acceptedAt.Equal(records[j].acceptedAt) {
			return bytes.Compare(records[i].txid[:], records[j].txid[:]) < 0
		}
		return records[i].acceptedAt.Before(records[j].acceptedAt)
	})
	s.markLoaded()
	return paymentReplayLoadResult{records: records, skipped: skipped, damagedHeader: damaged}, nil
}

func (s *directPaymentReplayStore) markLoaded() {
	s.metaMu.Lock()
	s.loaded = true
	s.metaMu.Unlock()
}

func (s *directPaymentReplayStore) recordsLoaded() bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.loaded
}

func encodePaymentReplayRecord(record persistedPaymentReplay) [directPaymentReplayRecordSize]byte {
	var raw [directPaymentReplayRecordSize]byte
	copy(raw[:chainhash.HashSize], record.txid[:])
	binary.BigEndian.PutUint64(raw[chainhash.HashSize:], uint64(record.acceptedAt.Unix()))
	binary.BigEndian.PutUint32(raw[chainhash.HashSize+8:], record.headerTip)
	binary.BigEndian.PutUint32(raw[directPaymentReplayRecordSize-4:], crc32.Checksum(raw[:directPaymentReplayRecordSize-4], directPaymentReplayCRC))
	return raw
}

func decodePaymentReplayRecord(raw []byte, now time.Time) (persistedPaymentReplay, bool) {
	if len(raw) != directPaymentReplayRecordSize {
		return persistedPaymentReplay{}, false
	}
	want := binary.BigEndian.Uint32(raw[directPaymentReplayRecordSize-4:])
	if crc32.Checksum(raw[:directPaymentReplayRecordSize-4], directPaymentReplayCRC) != want {
		return persistedPaymentReplay{}, false
	}
	var record persistedPaymentReplay
	copy(record.txid[:], raw[:chainhash.HashSize])
	if record.txid == (chainhash.Hash{}) {
		return persistedPaymentReplay{}, false
	}
	record.acceptedAt = time.Unix(int64(binary.BigEndian.Uint64(raw[chainhash.HashSize:])), 0)
	if record.acceptedAt.After(now.Add(5 * time.Minute)) {
		return persistedPaymentReplay{}, false
	}
	record.headerTip = binary.BigEndian.Uint32(raw[chainhash.HashSize+8:])
	return record, true
}

func (s *directPaymentReplayStore) put(record persistedPaymentReplay) error {
	if !s.recordsLoaded() {
		return errDirectPaymentReplayStoreUnavailable
	}
	if err := s.lockAppend(); err != nil {
		return err
	}
	defer s.unlockAppend()
	file := s.currentFile()
	if file == nil {
		return errDirectPaymentReplayStoreUnavailable
	}
	raw := encodePaymentReplayRecord(record)
	writer := s.appendWriter
	if writer == nil {
		writer = appendPaymentReplayRecord
	}
	if err := writer(file, raw[:]); err != nil {
		return fmt.Errorf("append the direct-payment replay record: %w", err)
	}
	s.metaMu.Lock()
	s.dirty = true
	s.metaMu.Unlock()
	return nil
}

func appendPaymentReplayRecord(file *os.File, raw []byte) error {
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if err := writeAll(file, raw); err != nil {
		return err
	}
	return file.Sync()
}

func writeAll(w io.Writer, value []byte) error {
	for len(value) > 0 {
		n, err := w.Write(value)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		value = value[n:]
	}
	return nil
}

func (s *directPaymentReplayStore) cleanAt(version uint64) bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return !s.dirty && s.rewritten == version
}

func (s *directPaymentReplayStore) lockAppend() error {
	select {
	case <-s.closing:
		return errDirectPaymentReplayStoreUnavailable
	case <-s.appendToken:
		select {
		case <-s.closing:
			s.unlockAppend()
			return errDirectPaymentReplayStoreUnavailable
		default:
			return nil
		}
	}
}

func (s *directPaymentReplayStore) unlockAppend() { s.appendToken <- struct{}{} }

func (s *directPaymentReplayStore) currentFile() *os.File {
	s.fileMu.RLock()
	defer s.fileMu.RUnlock()
	if s.closed {
		return nil
	}
	return s.file
}

func (s *directPaymentReplayStore) installFile(file *os.File) (*os.File, bool) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	if s.closed {
		return nil, false
	}
	old := s.file
	s.file = file
	return old, true
}
