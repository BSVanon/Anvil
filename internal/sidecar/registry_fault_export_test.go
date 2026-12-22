package sidecar

import (
	"context"
	"os"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// AfterRegistryWriteForTest faults the real mutation between rename and readback.
func (r *Registry) AfterRegistryWriteForTest(fault func()) {
	write := r.writeRegistry
	r.writeRegistry = func(data []byte, check func() error) (os.FileInfo, error) {
		staged, err := write(data, check)
		if err == nil {
			fault()
		}
		return staged, err
	}
}

func (r *Registry) FailRegistryDirectorySyncForTest() {
	r.writeRegistry = stateWriter(statePath(r.path), func(step sitesfile.AtomicWriteStep) error {
		if step == sitesfile.AtomicWriteDirSync {
			return sitesfile.ErrAtomicWriteDirSync
		}
		return nil
	})
}

// RegistryWatcherTickForTest runs the same reload as the daemon's timer.
func (r *Registry) RegistryWatcherTickForTest(ctx context.Context) error {
	return r.load(ctx, false)
}
