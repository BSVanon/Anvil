package headers

import (
	"bytes"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	p2pwire "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

// genesisHeader serializes a network's genesis block header (height 0) from
// its table in internal/chainnet. BSV mainnet's is the same as BTC's, since
// BSV shares that genesis; testnet's is testnet3's.
func genesisHeader(g chainnet.Genesis) []byte {
	h := wire.NewBlockHeader(
		g.Version,
		&p2pwire.Hash{}, // prev block (all zeros)
		mustHash(g.MerkleRoot),
		g.Bits,
		g.Nonce,
	)
	h.Timestamp = time.Unix(g.Time, 0)
	var buf bytes.Buffer
	_ = h.Serialize(&buf) // genesis header serialization can't fail
	if got := h.BlockHash(); got.String() != g.Hash {
		panic("chainnet: genesis header does not hash to its table hash")
	}
	return buf.Bytes()
}

// genesisHeaderBytes is the BSV mainnet genesis block header.
var genesisHeaderBytes = genesisHeader(chainnet.For(chainnet.Mainnet).Genesis)

func (s *Store) writeGenesis() error {
	var hdr wire.BlockHeader
	genesis := s.rules.genesis
	if err := hdr.Deserialize(bytes.NewReader(genesis)); err != nil {
		return fmt.Errorf("deserialize genesis: %w", err)
	}

	blockHash := hdr.BlockHash()
	heightBytes := make([]byte, 4)

	batch := new(leveldb.Batch)
	batch.Put(heightToKey(prefixHeader, 0), genesis)
	batch.Put(append(append([]byte{}, prefixHash...), blockHash[:]...), heightBytes)
	batch.Put(heightToKey(prefixMerkle, 0), hdr.MerkleRoot[:])
	batch.Put(keyTip, heightBytes) // height 0

	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("write genesis: %w", err)
	}
	s.tip = 0
	return nil
}

func mustHash(s string) *p2pwire.Hash {
	h, err := p2pwire.NewHashFromStr(s)
	if err != nil {
		panic(err)
	}
	return h
}
