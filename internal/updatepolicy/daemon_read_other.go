//go:build !linux && !darwin

package updatepolicy

func (RootScope) ReadDaemonFile(string, string, int, int, int64) ([]byte, error) {
	return nil, ErrUnsupportedSystem
}
