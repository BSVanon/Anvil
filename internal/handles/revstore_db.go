package handles

import (
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// RevocationSnapshot reads from the same overlay snapshot as the other decision inputs.
type RevocationSnapshot interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}

// RevocationDB is the live overlay database used by the single store owner.
// LevelDB fetches each value whole before its size check, including on iterator
// reads. Fetch allocation is linear in the stored size. Only this store writes
// hdl: keys and every write is capped, so an oversized value means database damage.
type RevocationDB interface {
	RevocationSnapshot
	NewIterator(*util.Range, *opt.ReadOptions) iterator.Iterator
	Write(*leveldb.Batch, *opt.WriteOptions) error
}
