package main

import (
	"reflect"
	"testing"
)

// A file the preflight walk of a subdirectory left alone is seen again by the
// plan's walk of the whole data directory: it is named once, and does not use
// up the ten-line cap twice.
func TestDeployNamesALinkedFileOnceAcrossWalks(t *testing.T) {
	saved := deployLinkedFiles
	deployLinkedFiles = nil
	t.Cleanup(func() { deployLinkedFiles = saved })

	first := noteNewLinkedFiles([]string{"/data/wallet/a", "/data/wallet/b"})
	second := noteNewLinkedFiles([]string{"/data/wallet/a", "/data/wallet/b", "/data/c", "/data/c"})
	if !reflect.DeepEqual(first, []string{"/data/wallet/a", "/data/wallet/b"}) || !reflect.DeepEqual(second, []string{"/data/c"}) {
		t.Fatalf("first=%v second=%v", first, second)
	}
	if want := []string{"/data/wallet/a", "/data/wallet/b", "/data/c"}; !reflect.DeepEqual(deployLinkedFiles, want) {
		t.Fatalf("noted = %v, want %v", deployLinkedFiles, want)
	}
}
