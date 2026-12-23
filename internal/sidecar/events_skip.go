package sidecar

import (
	"encoding/json"

	"github.com/syndtr/goleveldb/leveldb/util"
)

// A stored record that does not parse costs that record, not the journal:
// opening and pruning skip it and count it as a dropped event (the same
// counter a read page reports). Only LevelDB files that cannot be read at all
// take the reset path (errJournalUnreadable).

// lastGoodTime is the time of the newest record at or below seq last that
// parses, looking back at most eventScanLimit records. With none it is 0, so
// the next event takes the clock's time.
func (db *eventDB) lastGoodTime(last uint64) (int64, error) {
	it := db.NewIterator(&util.Range{Limit: nextEventKey}, nil)
	defer it.Release()
	for steps, ok := 0, it.Seek(eventKey(last)); ok && len(it.Key()) == 8 && steps < eventScanLimit; steps, ok = steps+1, it.Prev() {
		var event Event
		if json.Unmarshal(it.Value(), &event) == nil {
			return event.Time, it.Error()
		}
		db.skipped++
	}
	return 0, it.Error()
}

// noteSkipped moves the records skipped while opening or pruning into the
// dropped count and logs the coded warning once for the batch.
func (w *eventWorker) noteSkipped(db *eventDB) {
	if db == nil || db.skipped == 0 {
		return
	}
	n := db.skipped
	db.skipped = 0
	w.journal.noteDropped(n)
	w.journal.logger.Warn("sidecar event journal records skipped", "code", "ERR_SIDECAR_JOURNAL_SKIP", "count", n)
}
