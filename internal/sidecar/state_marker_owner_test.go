package sidecar

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func fileOwner(t *testing.T, path string) (uid, gid int, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	stat := info.Sys().(*syscall.Stat_t)
	return int(stat.Uid), int(stat.Gid), info.Mode().Perm()
}

// Item 4: every writer of the presence marker gives it the owner of the
// state file, or of the data dir before the state file exists, in mode 0600.
func TestMarkerWritersUseTheStateFileOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFileName)
	uid, gid := os.Geteuid(), os.Getegid()
	wantUID, wantGID := markerOwner(path)
	require.Equal(t, [2]int{uid, gid}, [2]int{wantUID, wantGID}, "before the state file exists the data dir's owner is used")

	require.NoError(t, markStateSaved(path))
	markerUID, markerGID, mode := fileOwner(t, markerPath(path))
	require.Equal(t, [2]int{uid, gid}, [2]int{markerUID, markerGID})
	require.Equal(t, os.FileMode(0600), mode)
	require.NoError(t, os.Remove(markerPath(path)))

	require.NoError(t, os.WriteFile(path, []byte("state"), 0600))
	require.NoError(t, writeStateMarker(path, []string{appTopic}))
	markerUID, markerGID, mode = fileOwner(t, markerPath(path))
	require.Equal(t, [2]int{uid, gid}, [2]int{markerUID, markerGID})
	require.Equal(t, os.FileMode(0600), mode)
	topics, present, ok := readStateMarker(path)
	require.True(t, present && ok)
	require.Equal(t, []string{appTopic}, topics)
}

// Item 4: a marker written by a command run as root, on a state file the
// daemon user owns, is owned by the daemon user, whether it is new, empty or
// replaces a marker an earlier root-run write left root-owned. Skipped
// unless the test runs as root.
func TestRootRunMarkerWritesStayReadableByTheDaemonUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to write a marker as root")
	}
	const daemonUID, daemonGID = 4242, 4243
	dir := t.TempDir()
	require.NoError(t, os.Chown(dir, daemonUID, daemonGID))
	require.NoError(t, os.Chmod(dir, 0o755))
	path := filepath.Join(dir, stateFileName)
	require.NoError(t, os.WriteFile(path, []byte("state"), 0600))
	require.NoError(t, os.Chown(path, daemonUID, daemonGID))
	want := [2]int{daemonUID, daemonGID}
	owned := func() [2]int {
		u, g, mode := fileOwner(t, markerPath(path))
		require.Equal(t, os.FileMode(0600), mode)
		return [2]int{u, g}
	}

	require.NoError(t, markStateSaved(path))
	require.Equal(t, want, owned(), "the empty marker")
	require.NoError(t, os.Remove(markerPath(path)))

	require.NoError(t, recordMarkerTopics(path, []string{appTopic}, true))
	require.Equal(t, want, owned(), "the marker before the state rename")
	require.NoError(t, os.Chown(markerPath(path), 0, 0))
	require.NoError(t, recordMarkerTopics(path, []string{appTopic, "app:next"}, false))
	require.Equal(t, want, owned(), "a replaced marker left root-owned")

	require.NoError(t, ensureStateMarker(path, []string{"app:third"}, func() error { return nil }))
	require.Equal(t, want, owned(), "a marker repaired by a load")
}
