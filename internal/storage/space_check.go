package storage

// CheckWritableDirectory reports whether path is a directory on a writable
// filesystem that this process may read, write and search: what saving a
// durable record into it needs.
func CheckWritableDirectory(path string) error {
	return checkWritableDirectory(path)
}
