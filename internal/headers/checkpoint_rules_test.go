package headers

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

// TestMainnetRulesHaveOneCheckpoint: mainnet's rules carry no further fixed
// blocks, so its checkpoint check is the one it always was.
func TestMainnetRulesHaveOneCheckpoint(t *testing.T) {
	if got := mainnetRules().checkpoints(); len(got) != 1 || got[0].height != 976000 {
		t.Fatalf("mainnet checkpoints %+v", got)
	}
	if got := rulesFor(chainnet.Testnet).checkpoints(); len(got) != 20 || got[0].height != 0 || got[len(got)-1].height != 1730000 {
		t.Fatalf("testnet checkpoints %+v", got)
	}
}
