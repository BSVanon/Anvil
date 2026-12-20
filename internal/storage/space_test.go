package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuxiliaryDiskSpaceCountsReservationsOnMatchingDevice(t *testing.T) {
	const (
		floor    = 5 * testGiB
		reserved = 64 << 10
		record   = 12 << 20
	)
	recovery := t.TempDir()
	s, _ := newTestStore(t, func(o *Options) {
		o.MinFreeBytes = floor
		o.FreeBytes = func(path string) (int64, error) {
			if path == recovery {
				return floor + record + reserved, nil
			}
			return 100 * testGiB, nil
		}
	})
	_, err := s.Reserve(reserved, 60, time.Minute)
	require.NoError(t, err)
	objects := filepath.Join(s.opts.Dir, objectsDirName)
	lookupErr := errors.New("disk identity unavailable")
	for _, tc := range []struct {
		name       string
		objectDisk uint64
		failedPath string
		want       error
	}{
		{"same device", 1, "", ErrFloorReached},
		{"separate devices", 2, "", nil},
		{"recovery lookup fails", 2, recovery, lookupErr},
		{"object lookup fails", 2, objects, lookupErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diskID := func(path string) (uint64, error) {
				if path == tc.failedPath {
					return 0, lookupErr
				}
				if path == recovery {
					return 1, nil
				}
				require.Equal(t, objects, path)
				return tc.objectDisk, nil
			}
			err := s.checkAuxiliaryDiskSpace(recovery, record, diskID)
			require.ErrorIs(t, err, tc.want)
		})
	}
}
