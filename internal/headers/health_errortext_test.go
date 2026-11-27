package headers

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
)

// TestPublicErrorTextIsFixed: /status shows an error only as fixed text: a
// rule's or a damage kind's own text however the error wraps it, the
// not-stored text for a key the database does not hold, and one generic
// phrase for anything else, so no file name, path or other storage detail
// reaches it.
func TestPublicErrorTextIsFixed(t *testing.T) {
	readErr, fileName := readErrorNamingAFile(t)
	const storage = "storage read error (see the node log)"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: bits 0x2100ffff are easier than the proof-of-work limit", ErrTargetOutOfRange), "target out of range"},
		{fmt.Errorf("%w: block ab at height 976000, the checkpoint is cd", ErrCheckpointMismatch), "checkpoint mismatch"},
		{fmt.Errorf("%w: work 1 at height 976501, the 144 headers before it average 9", ErrDifficultyFloor), "work below the difficulty floor"},
		{fmt.Errorf("header 0 at height 5: %w", ErrPrevHashMismatch), "prev hash mismatch"},
		{errNotStored, "no header stored at this height"},
		{fmt.Errorf("%w: 79 bytes stored, a header is 80", errUndecodable), "stored header cannot be decoded"},
		{fmt.Errorf("%w: stored block ab, the chain above it links to cd", errUnlinked), "stored header is not the block the header above it links to"},
		{fmt.Errorf("get: %w", leveldb.ErrNotFound), "no header stored at this height"},
		{readErr, storage},
		{fmt.Errorf("read header: %w", readErr), storage},
		{errors.New("leveldb: corruption on data-block: checksum mismatch [file=" + fileName + "]"), storage},
		{errors.Join(readErr, ErrCheckpointMismatch), "checkpoint mismatch"},
	} {
		got := publicErrorText(tc.err)
		if got != tc.want {
			t.Errorf("publicErrorText(%q) = %q, want %q", tc.err, got, tc.want)
		}
		if strings.Contains(got, fileName) || strings.Contains(got, "/") {
			t.Errorf("publicErrorText(%q) = %q shows storage detail", tc.err, got)
		}
	}
}
