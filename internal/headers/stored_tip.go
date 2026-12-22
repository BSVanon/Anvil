package headers

import (
	"encoding/binary"
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// ReadStoredTip lets offline doctor inspect an existing header store without
// opening it for writes, repair, or initialization.
func ReadStoredTip(path string) (uint32, error) {
	db, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tip, err := db.Get(keyTip, nil)
	if err != nil || len(tip) != 4 {
		return 0, errors.New("stored header tip unavailable")
	}
	return binary.BigEndian.Uint32(tip), nil
}
