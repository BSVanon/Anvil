package nodepost

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestNodePostProductionFileSync(t *testing.T) {
	const child = "ANVIL_TEST_FAIL_JOURNAL_FSYNC"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNodePostProductionFileSync$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("production file sync subprocess: %v\n%s", err, out)
		}
		return
	}
	ctx, dir, n := t.Context(), t.TempDir(), newPostTest()
	p := Open(dir, 0, n.deps())
	c := signedFixture(t, 1, 1)

	// Fail fsync at the syscall boundary on this thread of the subprocess.
	// Submit still uses the production file and directory sync functions.
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // seccomp_data.nr
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_FSYNC, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EIO)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	_, _, errno := unix.Syscall6(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&program)), 0, 0, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if id, err := p.Submit(ctx, "fixture", c.Signed, c.Reference, c.Funding); id != "" || !errors.Is(err, ErrNotWritten) {
		t.Fatalf("failed fsync must prevent rename: txid=%q, err=%v", id, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, journalName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("journal visible after failed fsync: %v", err)
	}
	processFixture(t, p)
	if len(n.posts) != 0 {
		t.Fatal("posted after failed fsync")
	}
}
