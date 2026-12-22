package nodepost

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	atomicPrefixBytes = 36
	EntryCap          = 64
	ByteCap           = 16 << 20

	journalName       = "nodepost.json"
	maxKeyBytes       = 128
	maxReferenceBytes = 128
)

type record struct {
	Key            string     `json:"key"`
	Started        uint32     `json:"started"`
	Original       Candidate  `json:"original"`
	Replacement    *Candidate `json:"replacement,omitempty"`
	ReadbackFailed bool       `json:"readback_failed,omitempty"`
}

type journal struct {
	Version int      `json:"version"`
	Entries []record `json:"entries"`
}

// HasPostingState reports pending entries or a blocked journal.
func HasPostingState(dir string) bool {
	j, err := readJournal(filepath.Join(dir, journalName))
	return err != nil || len(j.Entries) != 0
}

func readJournal(path string) (journal, error) {
	empty := journal{Version: 1, Entries: []record{}}
	data, err := readPrivateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	var j journal
	if err != nil || decodeStrict(data, &j) != nil || !j.valid() {
		return journal{}, ErrDurability
	}
	return j, nil
}

func readPrivateFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > ByteCap {
		return nil, ErrDurability
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrDurability
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, ByteCap+1))
	if err != nil || len(data) > ByteCap {
		return nil, ErrDurability
	}
	return data, nil
}

func decodeStrict(data []byte, dest any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := checkJSON(d, 0); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(dest) != nil || d.Decode(new(any)) != io.EOF {
		return ErrDurability
	}
	return nil
}

func checkJSON(d *json.Decoder, depth int) error {
	if depth > 8 {
		return ErrDurability
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	open, ok := token.(json.Delim)
	if !ok {
		if token == nil {
			return ErrDurability
		}
		return nil
	}
	seen := make(map[string]bool)
	for d.More() {
		if open == '{' {
			token, err = d.Token()
			key, ok := token.(string)
			if err != nil || !ok || key != strings.ToLower(key) || seen[key] {
				return ErrDurability
			}
			seen[key] = true
		}
		if err := checkJSON(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func (j journal) valid() bool {
	if j.Version != 1 || j.Entries == nil || len(j.Entries) > EntryCap {
		return false
	}
	keys := make(map[string]bool)
	coins := make(map[string]bool)
	txids := make(map[string]bool)
	for _, item := range j.Entries {
		if !validKey(item.Key) || keys[item.Key] || item.Started == 0 ||
			len(item.Original.Change) == 0 || !item.Original.valid() || txids[item.Original.TxID] {
			return false
		}
		keys[item.Key], txids[item.Original.TxID] = true, true
		for _, coin := range item.Original.Funding {
			if coins[coin] {
				return false
			}
			coins[coin] = true
		}
		if c := item.Replacement; c != nil {
			if len(c.Change) == 0 || !c.valid() || txids[c.TxID] || c.Reference == item.Original.Reference ||
				len(c.Funding) != 1 || len(item.Original.Funding) != 1 || c.Funding[0] != item.Original.Funding[0] {
				return false
			}
			txids[c.TxID] = true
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
	allAlarms := journal{Version: j.Version, Entries: append([]record{}, j.Entries...)}
	for i := range allAlarms.Entries {
		allAlarms.Entries[i].ReadbackFailed = true
	}
	data, err := json.Marshal(allAlarms)
	return err == nil && len(data) <= ByteCap
}

type journalSync struct {
	file func(*os.File) error
}

var diskSync = journalSync{file: (*os.File).Sync}

func saveJournal(path string, j journal) error { return diskSync.saveJournal(path, j) }

func (s journalSync) saveJournal(path string, j journal) error {
	data, err := json.Marshal(j)
	if err != nil || len(data) > ByteCap || len(j.Entries) > EntryCap {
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
