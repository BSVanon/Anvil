package p2p

import (
	"bytes"
	"fmt"

	"github.com/libsv/go-p2p/blockchain"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// verifyBlock confirms that a received block is the requested block and that
// its transactions match the merkle root committed by its header.
func verifyBlock(want *chainhash.Hash, m *wire.MsgBlock) error {
	if want == nil {
		return fmt.Errorf("missing requested block hash")
	}
	if m == nil || len(m.Transactions) == 0 {
		return fmt.Errorf("block has no transactions")
	}
	if got := m.Header.BlockHash(); got != *want {
		return fmt.Errorf("received block hash %s, want %s", got, want)
	}
	txHashes := make([][]byte, len(m.Transactions))
	for i, tx := range m.Transactions {
		if tx == nil {
			return fmt.Errorf("block has nil transaction")
		}
		hash := tx.TxHash()
		txHashes[i] = hash.CloneBytes()
	}
	merkle := blockchain.BuildMerkleTreeStore(txHashes)
	if !bytes.Equal(merkle[len(merkle)-1], m.Header.MerkleRoot[:]) {
		return fmt.Errorf("block transactions do not match header merkle root")
	}
	return nil
}
