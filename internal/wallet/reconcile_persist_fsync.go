package wallet

import "os"

// syncSettledDirectory makes the marker rename durable before settlement can
// become observable. The marker's temporary file was fsynced before rename.
func syncSettledDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return err
	}
	return dir.Close()
}
