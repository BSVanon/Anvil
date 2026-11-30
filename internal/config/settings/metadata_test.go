package settings

import (
	"errors"
	"os"
	"strings"
	"testing"
)

type fakeMetadataFile struct {
	mode     os.FileMode
	uid, gid int
	chmodErr error
	chownErr error
}

func (f *fakeMetadataFile) Chmod(mode os.FileMode) error {
	f.mode = mode
	return f.chmodErr
}

func (f *fakeMetadataFile) Chown(uid, gid int) error {
	f.uid, f.gid = uid, gid
	return f.chownErr
}

func TestSetFileModeAndOwnerUsesDirectoryOwnerForRoot(t *testing.T) {
	file := &fakeMetadataFile{}
	err := setFileModeAndOwner(file, "/data", 0660, 0, func(path string) (int, int, error) {
		if path != "/data" {
			t.Fatalf("owner path = %q", path)
		}
		return 123, 456, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if file.mode != 0660 || file.uid != 123 || file.gid != 456 {
		t.Fatalf("metadata = mode %o owner %d:%d", file.mode, file.uid, file.gid)
	}
}

func TestSetFileModeAndOwnerReportsMetadataFailures(t *testing.T) {
	tests := []struct {
		name string
		file *fakeMetadataFile
		want string
	}{
		{"chmod", &fakeMetadataFile{chmodErr: errors.New("denied")}, "set settings mode"},
		{"chown", &fakeMetadataFile{chownErr: errors.New("denied")}, "set settings ownership"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := setFileModeAndOwner(test.file, "/data", 0640, 0, func(string) (int, int, error) {
				return 1, 2, nil
			})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}
