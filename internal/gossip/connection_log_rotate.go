package gossip

import (
	"errors"
	"io"
	"log"
	"os"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// rotate moves the live file aside as <path>.1, replacing any older one, and
// reports whether the caller may write to a fresh live file. It runs under
// l.mu. A live file within the cap is renamed whole. A live file over the cap
// (a log left by an earlier release, or a cap lowered since) is cut: only its
// last cap bytes, from the first full line inside them, become <path>.1, so
// disk use stays at about twice the cap whatever the old size was. If the cut
// fails, the old bytes are dropped rather than kept unbounded.
func (l *ConnectionLog) rotate() bool {
	rotated := l.path + ".1"
	if l.fileSize <= l.maxFileBytes {
		err := os.Rename(l.path, rotated)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			l.warnRotation(err)
			return false
		}
		l.fileSize = 0
		l.rotations++
		return true
	}
	if err := l.cutToTail(rotated); err != nil {
		l.warnRotation(err)
		if rmErr := os.Remove(l.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return false
		}
	}
	l.fileSize = 0
	l.rotations++
	return true
}

func (l *ConnectionLog) warnRotation(err error) {
	if l.rotateWarned {
		return
	}
	l.rotateWarned = true
	log.Printf("mesh connection log: rotation failed, events are not written to the file until it succeeds, or the old bytes are dropped: %s", netguard.ErrorClass(err))
}

// cutToTail copies the last maxFileBytes of the live file, from the first line
// start inside them, to rotated (mode 0600), then removes the live file. The
// copy is bounded by the cap and streams in small chunks.
func (l *ConnectionLog) cutToTail(rotated string) error {
	src, err := os.Open(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	start := size - l.maxFileBytes
	if start < 0 {
		start = 0
	}
	// Find the first full line: the byte after the first newline at or past start.
	buf := make([]byte, 32<<10)
	lineStart := size // no newline found: keep nothing
	for pos := start; pos < size; {
		n, readErr := src.ReadAt(buf, pos)
		if i := indexNewline(buf[:n]); i >= 0 {
			lineStart = pos + int64(i) + 1
			break
		}
		pos += int64(n)
		if readErr != nil {
			break
		}
	}
	if err := os.Remove(rotated); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dst, err := os.OpenFile(rotated, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, io.NewSectionReader(src, lineStart, size-lineStart))
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(rotated)
		return copyErr
	}
	return os.Remove(l.path)
}

func indexNewline(b []byte) int {
	for i, c := range b {
		if c == '\n' {
			return i
		}
	}
	return -1
}
