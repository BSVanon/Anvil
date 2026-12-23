package main

import "testing"

// A bundle whose host-local settings already match changes nothing: the file
// is the bundle's bytes.
func TestIdentityImportUnchangedWhenHostLocalMatches(t *testing.T) {
	merged, kept, unchanged, err := keepHostLocalSettings([]byte(hostLocalSource), []byte(hostLocalSource))
	if err != nil || len(kept) != 0 || len(unchanged) != 0 || string(merged) != hostLocalSource {
		t.Fatalf("merged=%q kept=%v unchanged=%v err=%v", merged, kept, unchanged, err)
	}
}

// A host-local value written in a form the in-place editor refuses keeps the
// bundle's value, and is reported, rather than refusing the import.
func TestIdentityImportKeepsBundleValueItCannotEdit(t *testing.T) {
	deployed := "[node]\ndata_dir = \"/srv/new\"\n"
	bundled := "node.data_dir = \"/srv/old\"\n"
	merged, kept, unchanged, err := keepHostLocalSettings([]byte(deployed), []byte(bundled))
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 0 || len(unchanged) != 1 || unchanged[0] != "node.data_dir" || string(merged) != bundled {
		t.Fatalf("merged=%q kept=%v unchanged=%v", merged, kept, unchanged)
	}
}
