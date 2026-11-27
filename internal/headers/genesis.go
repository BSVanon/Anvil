package headers

import (
	"bytes"
	"fmt"
	"time"

	p2pwire "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

// BSV mainnet genesis block header (height 0).
var genesisHeaderBytes = func() []byte {
	// Hardcoded genesis block header for BSV mainnet.
	// This is the same as BTC genesis since BSV shares the same genesis.
	h := wire.NewBlockHeader(
		1,               // version
		&p2pwire.Hash{}, // prev block (all zeros)
		mustHash("4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b"), // merkle root
		0x1d00ffff, // bits
		2083236893, // nonce
	)
	h.Timestamp = time.Unix(1231006505, 0)
	var buf bytes.Buffer
	_ = h.Serialize(&buf) // genesis header serialization can't fail
	return buf.Bytes()
}()

func (s *Store) writeGenesis() error {
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(genesisHeaderBytes)); err != nil {
		return fmt.Errorf("deserialize genesis: %w", err)
	}

	blockHash := hdr.BlockHash()
	heightBytes := make([]byte, 4)

	batch := new(leveldb.Batch)
	batch.Put(heightToKey(prefixHeader, 0), genesisHeaderBytes)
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
