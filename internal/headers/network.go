package headers

import (
	"bytes"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
)

// ErrWrongNetwork is the fixed refusal when a header store holds the other
// network's genesis block.
var ErrWrongNetwork = errclass.Fixed("header store holds another network's chain")

// NewStoreForNetwork opens or creates a header store for network n: an
// empty store gets n's genesis block, and every header is checked against
// n's rules (rulesFor). A store whose height-0 header is the other
// network's genesis block is refused with ErrWrongNetwork; a store whose
// genesis cannot be read opens as NewStore opens it.
func NewStoreForNetwork(path string, n chainnet.Network) (*Store, error) {
	s, err := openStore(path, rulesFor(n))
	if err != nil {
		return nil, err
	}
	raw, err := s.HeaderAtHeight(0)
	if err == nil && bytes.Equal(raw, rulesFor(chainnet.Other(n)).genesis) {
		_ = s.Close()
		return nil, ErrWrongNetwork
	}
	return s, nil
}

// ActivationHeights reports the script activation heights of the store's
// network, so go-sdk's spv.Verify (spv.ActivationHeightsProvider) and the
// callers that ask the chain tracker verify scripts under that network's
// rules. A mainnet store reports mainnet's, the heights spv.Verify takes
// when a tracker does not say.
func (s *Store) ActivationHeights() scriptflag.ActivationHeights { return s.rules.scriptHeights }

// Genesis returns the store's network's genesis block header (80 bytes).
func (s *Store) Genesis() []byte { return append([]byte(nil), s.rules.genesis...) }
