package content

import (
	"os"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// Folder admission bounds.
const (
	// folderStampCap bounds the remembered verifications. Only a txid whose
	// file verified is remembered, so a request for a txid with no file can
	// never add one.
	folderStampCap = 4096
	// folderStampMaxAge is how long a verification is trusted before the
	// file's bytes are read and verified again even if it looks unchanged.
	folderStampMaxAge = 5 * time.Minute
)

// folderAdmitter answers the scoped rule "the transaction is in the local
// tx folder". Each check is one stat (txsource.FolderSource.Stat). The file
// is read and its bytes verified to hash to the txid (FolderSource.FetchRawTx)
// only when it is new, has changed size or modification time, or was last
// verified more than folderStampMaxAge ago. Without that, every request for
// a large folder file, served from the content cache in every other mode,
// would read and hash the whole file again.
//
// A remembered stamp only ever admits the txid it was verified for; the
// bytes served are still the ones fetchRawTx reads and checks, so a stamp
// that outlives a change to the file can never put the wrong content in a
// response.
type folderAdmitter struct {
	folder *txsource.FolderSource
	now    func() time.Time

	mu     sync.Mutex
	stamps map[string]folderStamp
}

type folderStamp struct {
	size     int64
	modTime  time.Time
	verified time.Time
}

// newFolderAdmitter returns nil without a folder; a nil admitter admits
// nothing.
func newFolderAdmitter(f *txsource.FolderSource) *folderAdmitter {
	if f == nil {
		return nil
	}
	return &folderAdmitter{folder: f, now: time.Now, stamps: make(map[string]folderStamp)}
}

func (a *folderAdmitter) admits(txid string) bool {
	if a == nil {
		return false
	}
	info, err := a.folder.Stat(txid)
	if err != nil {
		a.forget(txid)
		return false
	}
	now := a.now()
	if a.known(txid, info, now) {
		return true
	}
	if _, err := a.folder.FetchRawTx(txid); err != nil {
		a.forget(txid)
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.stamps[txid]; !ok && len(a.stamps) >= folderStampCap {
		for k := range a.stamps { // any one: the next check of it just reads its file again
			delete(a.stamps, k)
			break
		}
	}
	a.stamps[txid] = folderStamp{size: info.Size(), modTime: info.ModTime(), verified: now}
	return true
}

// known reports whether txid's file looks exactly as it did when it was last
// verified, recently enough to trust.
func (a *folderAdmitter) known(txid string, info os.FileInfo, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.stamps[txid]
	return ok && s.size == info.Size() && s.modTime.Equal(info.ModTime()) && now.Sub(s.verified) < folderStampMaxAge
}

func (a *folderAdmitter) forget(txid string) {
	a.mu.Lock()
	delete(a.stamps, txid)
	a.mu.Unlock()
}
