package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	depositRecordLimit = 4096
	depositFileLimit   = 1 << 20
	depositAccepted    = "accepted"
	depositFilename    = "wallet-deposits.json"
)

type depositRecord struct {
	Digest     string    `json:"digest"`
	Outcome    string    `json:"outcome"`
	Satoshis   *uint64   `json:"satoshis"`
	RecordedAt time.Time `json:"recorded_at"`
}

type depositRecords map[string]depositRecord

func depositDigest(payments map[uint32]*sdk.Payment) string {
	type selection struct {
		Index  uint32
		Prefix string
		Suffix string
		Sender string
	}
	ordered := make([]selection, 0, len(payments))
	for _, index := range slices.Sorted(maps.Keys(payments)) {
		payment := payments[index]
		key := depositKeyID(payment)
		ordered = append(ordered, selection{index, key.DerivationPrefix, key.DerivationSuffix, payment.SenderIdentityKey.ToDERHex()})
	}
	// Only primitive JSON types are used in the digest's canonical encoding.
	data, _ := json.Marshal(ordered)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// Both the read and the following save run under the wallet's deposit mutex.
func readDepositRecords(path string) (depositRecords, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(depositRecords), nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, depositFileLimit+1))
	if err != nil {
		return nil, err
	}
	var records depositRecords
	if len(data) > depositFileLimit || json.Unmarshal(data, &records) != nil ||
		records == nil || len(records) > depositRecordLimit {
		return nil, errors.New("invalid deposit record file")
	}
	for txid, record := range records {
		if !depositHash(txid) || !depositHash(record.Digest) || record.Outcome != depositAccepted || record.RecordedAt.IsZero() {
			return nil, errors.New("invalid deposit record")
		}
	}
	return records, nil
}

func depositHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

// Deposit holds depositMu while reading and validating records.
func (nw *NodeWallet) invalidDepositAmount(ctx context.Context, txid string) error {
	if !nw.depositAmountLogged {
		nw.logger.WarnContext(ctx, "invalid wallet deposit record amount", "txid", txid)
		nw.depositAmountLogged = true
	}
	return DepositUnavailable
}

// Sweep only on open, before requests can create their own staging files.
func sweepDepositTemps(path string) error {
	dir, prefix := filepath.Dir(path), filepath.Base(path)+"."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var sweepErr error
	for _, entry := range entries {
		suffix, owned := strings.CutPrefix(entry.Name(), prefix)
		if !owned || !strings.HasSuffix(suffix, ".tmp") || !entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			sweepErr = errors.Join(sweepErr, err)
		}
	}
	return sweepErr
}

func (records depositRecords) save(path, txid string, record depositRecord) error {
	if _, replacing := records[txid]; !replacing && len(records) == depositRecordLimit {
		var oldest string
		var earliest time.Time
		for id, entry := range records {
			if oldest == "" || entry.RecordedAt.Before(earliest) || (entry.RecordedAt.Equal(earliest) && id < oldest) {
				oldest, earliest = id, entry.RecordedAt
			}
		}
		delete(records, oldest)
	}
	records[txid] = record
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return sitesfile.AtomicWriteFile(path, data, 0o600, -1, -1)
}

func syncDepositRecords(path string) error {
	return fsutil.SyncDir(filepath.Dir(path))
}
