package api

import (
	"errors"
	"fmt"
	"os"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

const (
	replayMaintenanceActive = uint32(1 << iota)
	replayMaintenanceClosing
)

type directPaymentReplayFileOps struct {
	stat      func(*os.File) (os.FileInfo, error)
	readAt    func(*os.File, []byte, int64) (int, error)
	openTemp  func(string, int, os.FileMode) (*os.File, error)
	writeTemp func(*os.File, []byte) error
	syncTemp  func(*os.File) error
	rename    func(string, string) error
	syncDir   func(string) error
	remove    func(string) error
}

func normalizedPaymentReplayFileOps(injected *directPaymentReplayFileOps) directPaymentReplayFileOps {
	ops := directPaymentReplayFileOps{}
	if injected != nil {
		ops = *injected
	}
	if ops.stat == nil {
		ops.stat = func(file *os.File) (os.FileInfo, error) { return file.Stat() }
	}
	if ops.readAt == nil {
		ops.readAt = func(file *os.File, value []byte, offset int64) (int, error) { return file.ReadAt(value, offset) }
	}
	if ops.openTemp == nil {
		ops.openTemp = os.OpenFile
	}
	if ops.writeTemp == nil {
		ops.writeTemp = func(file *os.File, value []byte) error { return writeAll(file, value) }
	}
	if ops.syncTemp == nil {
		ops.syncTemp = func(file *os.File) error { return file.Sync() }
	}
	if ops.rename == nil {
		ops.rename = os.Rename
	}
	if ops.syncDir == nil {
		ops.syncDir = fsutil.SyncDir
	}
	if ops.remove == nil {
		ops.remove = os.Remove
	}
	return ops
}

var errPaymentReplayTempCleanup = errors.New("remove the direct-payment replay temporary file")

func (s *directPaymentReplayStore) cleanupReplayTemp() error {
	err := s.ops.remove(s.tempPath)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errPaymentReplayTempCleanup
}

func (s *directPaymentReplayStore) abandonReplayTemp(temp *os.File, cause error) error {
	if temp != nil {
		if err := temp.Close(); err != nil {
			cause = errors.Join(cause, fmt.Errorf("close the direct-payment replay temporary file: %w", err))
		}
	}
	if err := s.cleanupReplayTemp(); err != nil {
		cause = errors.Join(cause, err)
	}
	return cause
}

func (s *directPaymentReplayStore) beginMaintenanceStep() bool {
	for {
		state := s.maintenance.Load()
		if state&replayMaintenanceClosing != 0 {
			return false
		}
		if state&replayMaintenanceActive != 0 {
			return false
		}
		if s.maintenance.CompareAndSwap(state, state|replayMaintenanceActive) {
			return true
		}
	}
}

func (s *directPaymentReplayStore) endMaintenanceStep() {
	for {
		state := s.maintenance.Load()
		if s.maintenance.CompareAndSwap(state, state&^replayMaintenanceActive) {
			return
		}
	}
}

func (s *directPaymentReplayStore) stopMaintenance() {
	for {
		state := s.maintenance.Load()
		if state&replayMaintenanceClosing != 0 || s.maintenance.CompareAndSwap(state, state|replayMaintenanceClosing) {
			return
		}
	}
}

func (s *directPaymentReplayStore) maintenanceStep(step func() error) error {
	if !s.beginMaintenanceStep() {
		return errDirectPaymentReplayStoreUnavailable
	}
	defer s.endMaintenanceStep()
	return step()
}

// rewrite writes the bulk snapshot without the append lock. Each filesystem
// step claims the maintenance state first. Close sets that same state, so a
// step that had not started when Close began cannot write or rename afterward.
func (s *directPaymentReplayStore) rewrite(initial paymentReplaySnapshot, final func(uint64) paymentReplaySnapshot) error {
	if !s.recordsLoaded() {
		return errors.New("direct-payment replay record was not loaded")
	}
	for {
		if err := s.cleanupReplayTemp(); err != nil {
			return err
		}
		var temp *os.File
		err := s.maintenanceStep(func() error {
			var openErr error
			temp, openErr = s.ops.openTemp(s.tempPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
			return openErr
		})
		if err != nil {
			return s.abandonReplayTemp(temp, fmt.Errorf("create the direct-payment replay temporary file: %w", err))
		}
		if err := s.writeReplayFile(temp, initial.records); err != nil {
			return s.abandonReplayTemp(temp, err)
		}
		if s.beforeFinal != nil {
			s.beforeFinal()
		}
		if err := s.lockAppend(); err != nil {
			return s.abandonReplayTemp(temp, err)
		}
		delta := final(initial.acceptSeq)
		if delta.removalVersion != initial.removalVersion {
			s.unlockAppend()
			if err := s.abandonReplayTemp(temp, nil); err != nil {
				return err
			}
			initial = final(0)
			continue
		}
		for _, record := range delta.records {
			raw := encodePaymentReplayRecord(record)
			if err := s.writeReplayTemp(temp, raw[:]); err != nil {
				s.unlockAppend()
				return s.abandonReplayTemp(temp, fmt.Errorf("finish the direct-payment replay rewrite: %w", err))
			}
		}
		if err := s.syncReplayTemp(temp); err != nil {
			s.unlockAppend()
			return s.abandonReplayTemp(temp, fmt.Errorf("sync the direct-payment replay rewrite: %w", err))
		}
		if s.beforeRename != nil {
			s.beforeRename()
		}
		if err := s.maintenanceStep(func() error { return s.ops.rename(s.tempPath, s.path) }); err != nil {
			s.unlockAppend()
			return s.abandonReplayTemp(temp, fmt.Errorf("install the direct-payment replay rewrite: %w", err))
		}
		old, installed := s.installFile(temp)
		if !installed {
			_ = temp.Close()
			s.unlockAppend()
			return errors.Join(errDirectPaymentReplayStoreUnavailable, s.cleanupReplayTemp())
		}
		if old != nil {
			_ = old.Close()
		}
		if err := s.maintenanceStep(func() error { return s.ops.syncDir(s.dir) }); err != nil {
			s.unlockAppend()
			return errors.Join(fmt.Errorf("sync the direct-payment replay directory: %w", err), s.cleanupReplayTemp())
		}
		s.metaMu.Lock()
		s.dirty = false
		s.rewritten = delta.version
		s.metaMu.Unlock()
		s.unlockAppend()
		return nil
	}
}

func (s *directPaymentReplayStore) writeReplayFile(file *os.File, records []persistedPaymentReplay) error {
	if err := s.writeReplayTemp(file, directPaymentReplayMagic[:]); err != nil {
		return fmt.Errorf("write the direct-payment replay header: %w", err)
	}
	for _, record := range records {
		raw := encodePaymentReplayRecord(record)
		if err := s.writeReplayTemp(file, raw[:]); err != nil {
			return fmt.Errorf("write the direct-payment replay snapshot: %w", err)
		}
	}
	if err := s.syncReplayTemp(file); err != nil {
		return fmt.Errorf("sync the direct-payment replay snapshot: %w", err)
	}
	return nil
}

func (s *directPaymentReplayStore) writeReplayTemp(file *os.File, value []byte) error {
	return s.maintenanceStep(func() error { return s.ops.writeTemp(file, value) })
}

func (s *directPaymentReplayStore) syncReplayTemp(file *os.File) error {
	return s.maintenanceStep(func() error { return s.ops.syncTemp(file) })
}

func (s *directPaymentReplayStore) close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.stopMaintenance()
		close(s.closing)
		s.fileMu.Lock()
		s.closed = true
		file := s.file
		s.file = nil
		s.fileMu.Unlock()
		if file != nil {
			closeErr = file.Close()
		}
	})
	if err := s.cleanupReplayTemp(); err != nil {
		closeErr = errors.Join(closeErr, err)
	}
	return closeErr
}
