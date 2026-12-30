package ordtrack

import (
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/errclass"
)

func TestVersionLookupDiagnosticReasons(t *testing.T) {
	db, err := openStore(filepath.Join(t.TempDir(), "versions"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.close() })
	const locator = "test-locator"
	tracker := &Tracker{db: db, chains: map[string]*chain{locator: {tracked: true}}}
	for _, tc := range []struct{ name, record, reason string }{
		{"store", "{", "read version locator"},
		{"reconciliation", `{"origin":"test-locator","seq":0}`, "check best-chain anchors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.db.Put(outpointKey(locator), []byte(tc.record), nil); err != nil {
				t.Fatal(err)
			}
			_, err := tracker.ResolveVersionAt(locator, 0)
			if got := errclass.Reason(err); got != tc.reason {
				t.Fatalf("reason = %q, want %q (error %v)", got, tc.reason, err)
			}
		})
	}
}
