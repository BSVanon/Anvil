package chainnet

import (
	"regexp"
	"testing"
)

// TestTestnetCheckpointsAreOrdered: the testnet table's further checkpoints
// are go-chaincfg v1.7.1's testnet list (19 blocks, 546 to 1730000; the
// values were compared with that module's params.go when they were copied, and
// the headers package checks height 546 against the recorded real headers),
// ascending, with well-formed hashes; mainnet's table adds none. go-chaincfg
// is not a direct dependency of this module, so the list is not imported here.
func TestTestnetCheckpointsAreOrdered(t *testing.T) {
	got := For(Testnet).Checkpoints
	if len(got) != 19 || got[0].Height != 546 || got[len(got)-1].Height != 1730000 {
		t.Fatalf("testnet checkpoints %+v", got)
	}
	hash := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for i, cp := range got {
		if !hash.MatchString(cp.Hash) {
			t.Errorf("checkpoint %d hash %q", i, cp.Hash)
		}
		if i > 0 && cp.Height <= got[i-1].Height {
			t.Errorf("checkpoint %d is not above the one before it", i)
		}
	}
	if len(For(Mainnet).Checkpoints) != 0 {
		t.Fatalf("mainnet checkpoints %+v", For(Mainnet).Checkpoints)
	}
}
