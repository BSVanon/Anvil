package nodepost

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/strictjson"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	atomicPrefixBytes = 36
	EntryCap          = 64
	ByteCap           = 16 << 20
	manualByteCap     = 8 << 20
	manualHeadroom    = 128 * EntryCap

	journalName       = publication.JournalFileName
	maxKeyBytes       = 128
	maxReferenceBytes = 128
)

type record = Entry

type journal struct {
	Version   int             `json:"version"`
	Entries   []record        `json:"entries"`
	Receipts  []ManualReceipt `json:"receipts,omitempty"`
	Published []PublishedMint `json:"published,omitempty"`
}

// HasPostingState reports pending entries or a blocked journal.
func HasPostingState(dir string) bool {
	j, err := readJournal(filepath.Join(dir, journalName))
	return err != nil || len(j.Entries) != 0
}

const maxCombinedJournalBytes = ByteCap + publication.MaxLegacyBytes + (1 << 20)

// NeedsPostingDoctor reports whether the CLI needs posting diagnostics.
// Delivery-only entries are reported through the publication warning.
func NeedsPostingDoctor(dir string) bool {
	j, err := readJournal(filepath.Join(dir, journalName))
	return err != nil || slices.ContainsFunc(j.Entries, func(e record) bool {
		// Any intent, a manual or automatic withdrawal or a mint, can be held
		// by a size or journal-full refusal only the daemon knows; it reports
		// the reason. An entry past StageIntent is never held this way.
		return e.Stage == StageSigned || e.Stage == StageIntent || e.LegacyNamesUnavailable() || e.Lost() ||
			Orphaned(j.Entries, e)
	})
}

func readJournal(path string) (journal, error) {
	empty := journal{Version: journalVersion, Entries: []record{}}
	data, err := readPrivateFileLimit(path, maxCombinedJournalBytes)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	var j journal
	if err != nil || decodeStrict(data, &j) != nil || !j.valid() || !j.integrityValid(data) || !j.fitsBytes(data) {
		return journal{}, ErrDurability
	}
	return j, nil
}

func readPrivateFile(path string) ([]byte, error) {
	return readPrivateFileLimit(path, ByteCap)
}

func readPrivateFileLimit(path string, limit int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > int64(limit) {
		return nil, ErrDurability
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrDurability
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, ErrDurability
	}
	return data, nil
}

func decodeStrict(data []byte, dest any) error {
	return strictjson.Decode(data, dest, false)
}

// Candidate validation has already checked that each list has distinct inputs.
func sameFunding(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	coins := make(map[string]bool, len(a))
	for _, coin := range a {
		coins[coin] = true
	}
	for _, coin := range b {
		if !coins[coin] {
			return false
		}
	}
	return true
}

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@+-]*$`)

func validKey(key string) bool {
	return len(key) <= maxKeyBytes && keyPattern.MatchString(key)
}

func (c Candidate) valid() bool {
	tx, err := atomicSubject(c.Signed)
	if err != nil || tx.TxID().String() != c.TxID || len(c.Reference) == 0 ||
		len(c.Reference) > maxReferenceBytes || len(c.Funding) == 0 || len(c.Funding) != len(tx.Inputs) {
		return false
	}
	seen := make(map[string]bool)
	for i, input := range tx.Inputs {
		coin := (transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}).String()
		if coin != c.Funding[i] || seen[coin] || input.UnlockingScript == nil || len(*input.UnlockingScript) == 0 {
			return false
		}
		seen[coin] = true
	}
	var previous uint32
	for i, change := range c.Change {
		if uint64(change.Index) >= uint64(len(tx.Outputs)) || i > 0 && change.Index <= previous ||
			change.Prefix == "" || change.Suffix == "" {
			return false
		}
		previous = change.Index
	}
	return true
}

func atomicSubject(data []byte) (*transaction.Transaction, error) {
	if len(data) == 0 || len(data) > ByteCap {
		return nil, ErrInput
	}
	beef, id, err := transaction.NewBeefFromAtomicBytes(data)
	if err != nil || id == nil {
		return nil, ErrInput
	}
	// The SDK validates the graph but permits a suffix on the wire.
	// Compare lengths so valid dependency orderings remain interchangeable.
	body, err := beef.Bytes()
	if err != nil || len(data) != atomicPrefixBytes+len(body) {
		return nil, ErrInput
	}
	tx := beef.FindAtomicTransactionByHash(id)
	if tx == nil || !tx.TxID().Equal(*id) {
		return nil, ErrInput
	}
	return tx, nil
}

// Admission reserves the exact growth of a read-back alarm for every entry.
func journalFits(j journal) bool {
	allAlarms := journal{Version: j.Version, Entries: append([]record{}, j.Entries...), Receipts: j.Receipts, Published: j.Published}
	for i := range allAlarms.Entries {
		entry := &allAlarms.Entries[i]
		entry.ReadbackFailed = true
		if entry.Kind == LegacyDelivery {
			continue
		}
		if entry.Kind != postingOnly && entry.Stage == StageSigned {
			// A settlement checkpoint adds an outcome and may reset delivery.
			entry.Outcome = entry.Original.TxID
			entry.LocalAdmitted = false
			entry.Trackers = slices.Clone(entry.Trackers)
			for k := range entry.Trackers {
				entry.Trackers[k].Delivered = false
			}
		}
	}
	data, err := allAlarms.encode()
	return err == nil && allAlarms.fitsBytes(data)
}

func (j journal) fitsBytes(encoded []byte) bool {
	// Manual entries keep their own limit inside the shared ceiling.
	if slices.ContainsFunc(j.Entries, func(e record) bool { return e.Kind == ManualWithdrawal }) && !j.manualFits(manualByteCap) {
		return false
	}
	if len(encoded) <= ByteCap {
		return true
	}
	if len(encoded) > maxCombinedJournalBytes {
		return false
	}
	keep := slices.DeleteFunc(slices.Clone(j.Entries), func(e record) bool { return e.Kind == LegacyDelivery })
	if len(keep) == len(j.Entries) {
		return false
	}
	j.Entries = keep
	managed, err := j.encode()
	return err == nil && len(managed) <= ByteCap
}

func (j journal) manualFits(limit int) bool {
	manual := journal{Version: j.Version}
	for _, entry := range j.Entries {
		if entry.Kind == ManualWithdrawal {
			manual.Entries = append(manual.Entries, entry)
		}
	}
	data, err := manual.encode()
	return err == nil && len(data) <= limit
}

type journalSync struct {
	file func(*os.File) error
}

var diskSync = journalSync{file: (*os.File).Sync}

func saveJournal(path string, j journal) error { return diskSync.saveJournal(path, j) }

func (s journalSync) saveJournal(path string, j journal) error {
	data, err := j.encode()
	if err != nil || !j.fitsBytes(data) || len(j.Entries) > EntryCap+legacyEntryCap {
		return ErrNotWritten
	}
	return s.write(path, data)
}

func (s journalSync) write(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".nodepost-*")
	if err != nil {
		return ErrNotWritten
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = s.file(f)
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		return ErrNotWritten
	}
	if s.syncDir(dir) != nil {
		return ErrDurability
	}
	return nil
}

func syncDir(dir string) error { return diskSync.syncDir(dir) }

func (s journalSync) syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return ErrDurability
	}
	defer d.Close()
	if s.file(d) != nil {
		return ErrDurability
	}
	return nil
}
