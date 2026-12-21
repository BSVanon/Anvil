package sidecar

import "context"

// AfterRegistryWriteForTest faults the real mutation between rename and readback.
func (r *Registry) AfterRegistryWriteForTest(fault func()) {
	write := r.writeRegistry
	r.writeRegistry = func(data []byte, check func() error) error {
		err := write(data, check)
		if err == nil {
			fault()
		}
		return err
	}
}

// RegistryWatcherTickForTest runs the same reload as the daemon's timer.
func (r *Registry) RegistryWatcherTickForTest(ctx context.Context) error {
	return r.load(ctx, false)
}
