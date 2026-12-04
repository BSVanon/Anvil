package releasechain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/script/interpreter"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

const (
	MaxPublishJournalTransactions = 1 + 2*MaxPartsPerBinary + 1
	// One maximum part plus the manifest and per-entry graph overhead leaves
	// ample room for the largest child or fan-out EF produced by this format.
	MaxJournalSidecarData = MaxPartData + MaxManifestData + MaxPublishJournalTransactions*256
)

type JournalGraphTransaction struct {
	Kind, Name, Txid, SidecarSHA256 string
	SidecarSize                     int64
	Fee                             uint64
}

type JournalGraph struct {
	Tag, FundingTxid, ManifestTxid  string
	ChangeAddress, DiscoveryAddress string
	FundingLock                     *script.Script
	Funding                         []FundingOutpoint
	Transactions                    []JournalGraphTransaction
	SidecarDir                      string
	Verify                          func(string, []byte, []byte) (*ec.PublicKey, error)
}

// ValidatePublishJournal proves that canonical EF sidecars match the
// caller-authenticated journal's txids, sources, outputs, fees, manifest data,
// and order; that every input unlocks its EF source under post-Genesis fork-ID
// rules; and that the release signature verifies. Callers must verify the
// journal MAC before calling it.
func ValidatePublishJournal(graph JournalGraph) error {
	if graph.FundingLock == nil || !txidPattern.MatchString(graph.FundingTxid) || !txidPattern.MatchString(graph.ManifestTxid) {
		return errors.New("publish journal graph metadata is invalid")
	}
	if _, err := mainnetP2PKHLock(graph.DiscoveryAddress); err != nil {
		return errors.New("publish journal discovery address is invalid")
	}
	entries := graph.Transactions
	if len(entries) < 3 || len(entries) > MaxPublishJournalTransactions {
		return fmt.Errorf("publish journal has %d transactions; allowed range is 3..%d", len(entries), MaxPublishJournalTransactions)
	}
	for i, entry := range entries {
		if !txidPattern.MatchString(entry.Txid) {
			return fmt.Errorf("journal transaction %d has invalid txid %s", i+1, BoundedQuote(entry.Txid))
		}
		if !validSHA256(entry.SidecarSHA256) || entry.SidecarSize < 1 || entry.SidecarSize > MaxJournalSidecarData {
			return fmt.Errorf("journal transaction %s has invalid sidecar metadata", BoundedQuote(entry.Txid))
		}
	}
	if entries[0].Kind != "fanout" || entries[0].Name != "fan-out" {
		return errors.New("journal transactions do not begin with the fan-out")
	}

	manifestEntry := entries[len(entries)-1]
	manifestTx, err := readJournalEF(graph.SidecarDir, manifestEntry)
	if err != nil {
		return err
	}
	if manifestEntry.Kind != "manifest" || manifestEntry.Txid != graph.ManifestTxid {
		return errors.New("journal does not end with its named manifest transaction")
	}
	if err := validateActualFee(manifestTx, manifestEntry); err != nil {
		return err
	}
	manifestRecord, err := journalBRecord(manifestTx, ManifestMediaType, ManifestEncoding, graph.DiscoveryAddress)
	if err != nil {
		return fmt.Errorf("manifest transaction: %w", err)
	}
	manifest, err := DecodeManifest(manifestRecord.Data)
	if err != nil {
		return err
	}
	if manifest.Tag != graph.Tag {
		return fmt.Errorf("manifest tag %s does not match command tag %s", BoundedQuote(manifest.Tag), BoundedQuote(graph.Tag))
	}
	manifestName := "anvil-" + manifest.Tag + "-manifest.json"
	if manifestEntry.Name != manifestName || string(manifestRecord.Filename) != manifestName {
		return errors.New("manifest filename does not match its tag")
	}
	parsedSig, err := release.ParseSigFile(manifest.Signature)
	if err != nil {
		return fmt.Errorf("parse manifest signature: %w", err)
	}
	verify := graph.Verify
	if verify == nil {
		verify = release.Verify
	}
	if _, err := verify(manifest.Tag, manifest.Checksums, parsedSig); err != nil {
		return fmt.Errorf("verify manifest signature: %w", err)
	}

	wantEntries := 2
	for _, binary := range manifest.Binaries {
		wantEntries += len(binary.Parts)
	}
	if wantEntries != len(entries) {
		return errors.New("journal transaction count does not match manifest parts")
	}
	if err := validateBuildBinaryOrder(manifest.Binaries); err != nil {
		return err
	}

	fanout, err := readJournalEF(graph.SidecarDir, entries[0])
	if err != nil {
		return err
	}
	if err := validateInputScripts(fanout, entries[0]); err != nil {
		return err
	}
	if err := validateFanout(graph, fanout); err != nil {
		return err
	}

	entryIndex := 1
	spent := make(map[uint32]bool)
	for _, binary := range manifest.Binaries {
		hash := sha256.New()
		var size int64
		for partIndex, partTxid := range binary.Parts {
			entry := entries[entryIndex]
			wantName := fmt.Sprintf("%s.zst.%03d", binary.Name, partIndex+1)
			if entry.Kind != "part" || entry.Name != wantName || entry.Txid != partTxid {
				return fmt.Errorf("journal part %d for %s does not match the manifest", partIndex+1, BoundedQuote(binary.Name))
			}
			tx, readErr := readJournalEF(graph.SidecarDir, entry)
			if readErr != nil {
				return readErr
			}
			if scriptErr := validateInputScripts(tx, entry); scriptErr != nil {
				return scriptErr
			}
			record, childErr := validateChild(tx, fanout, entryIndex-1, entry, PartMediaType, PartEncoding, wantName, "", spent)
			if childErr != nil {
				return childErr
			}
			if len(record.Data) > MaxPartData {
				return fmt.Errorf("part %d for %s exceeds %d bytes", partIndex+1, BoundedQuote(binary.Name), MaxPartData)
			}
			if int64(len(record.Data)) > binary.CompressedSize-size {
				return fmt.Errorf("parts for %s exceed declared compressed size", BoundedQuote(binary.Name))
			}
			_, _ = hash.Write(record.Data)
			size += int64(len(record.Data))
			entryIndex++
		}
		if size != binary.CompressedSize || hex.EncodeToString(hash.Sum(nil)) != binary.CompressedSHA256 {
			return fmt.Errorf("assembled parts for %s do not match compressed size and SHA-256", BoundedQuote(binary.Name))
		}
	}
	if _, err := validateChild(manifestTx, fanout, entryIndex-1, manifestEntry, ManifestMediaType, ManifestEncoding, manifestName, graph.DiscoveryAddress, spent); err != nil {
		return err
	}
	if err := validateInputScripts(manifestTx, manifestEntry); err != nil {
		return err
	}
	return nil
}

func validateInputScripts(tx *transaction.Transaction, entry JournalGraphTransaction) error {
	for i, input := range tx.Inputs {
		source := input.SourceTxOutput()
		if source == nil {
			return fmt.Errorf("transaction %s input %d has no EF source output", BoundedQuote(entry.Txid), i+1)
		}
		if err := interpreter.NewEngine().Execute(
			interpreter.WithTx(tx, i, source),
			interpreter.WithForkID(),
			interpreter.WithAfterGenesis(),
		); err != nil {
			return fmt.Errorf("transaction %s input %d unlocking script is invalid: %s", BoundedQuote(entry.Txid), i+1, BoundedQuote(err.Error()))
		}
	}
	return nil
}

func readJournalEF(dir string, entry JournalGraphTransaction) (*transaction.Transaction, error) {
	path := filepath.Join(dir, entry.Txid+".ef")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect sidecar %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("sidecar %s is not a regular file", path)
	}
	if info.Size() != entry.SidecarSize || info.Size() > MaxJournalSidecarData {
		return nil, fmt.Errorf("sidecar %s has size %d; journal records %d", path, info.Size(), entry.SidecarSize)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, MaxJournalSidecarData+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.New("read journal sidecar failed")
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != entry.SidecarSHA256 {
		return nil, fmt.Errorf("sidecar %s SHA-256 does not match the journal", path)
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("sidecar %s is not a valid EF transaction: %w", path, err)
	}
	roundTrip, err := tx.EF()
	if err != nil || !bytes.Equal(roundTrip, raw) {
		return nil, fmt.Errorf("sidecar %s is not canonical EF", path)
	}
	if tx.TxID().String() != entry.Txid {
		return nil, fmt.Errorf("sidecar %s transaction id does not match the journal", path)
	}
	return tx, nil
}

func validateActualFee(tx *transaction.Transaction, entry JournalGraphTransaction) error {
	var sources, outputs uint64
	for _, input := range tx.Inputs {
		source := input.SourceTxOutput()
		if source == nil || ^uint64(0)-sources < source.Satoshis {
			return fmt.Errorf("transaction %s has invalid EF source amounts", BoundedQuote(entry.Txid))
		}
		sources += source.Satoshis
	}
	for _, output := range tx.Outputs {
		if ^uint64(0)-outputs < output.Satoshis {
			return fmt.Errorf("transaction %s has invalid output amounts", BoundedQuote(entry.Txid))
		}
		outputs += output.Satoshis
	}
	if outputs > sources || sources-outputs != entry.Fee {
		return fmt.Errorf("transaction %s fee does not match its EF", BoundedQuote(entry.Txid))
	}
	return nil
}

func validateFanout(graph JournalGraph, tx *transaction.Transaction) error {
	if len(tx.Inputs) != len(graph.Funding) {
		return errors.New("fan-out inputs do not match journal funding outpoints")
	}
	for i, input := range tx.Inputs {
		outpoint := graph.Funding[i]
		source := input.SourceTxOutput()
		if input.SourceTXID == nil || input.SourceTXID.String() != graph.FundingTxid || outpoint.Txid != graph.FundingTxid || input.SourceTxOutIndex != outpoint.Vout || source == nil || source.Satoshis != outpoint.Satoshis || source.LockingScript == nil || !bytes.Equal(source.LockingScript.Bytes(), graph.FundingLock.Bytes()) {
			return fmt.Errorf("fan-out input %d does not match the named funding transaction", i+1)
		}
	}
	children := graph.Transactions[1:]
	if len(tx.Outputs) < len(children) || len(tx.Outputs) > len(children)+1 {
		return errors.New("fan-out has unexpected outputs")
	}
	for i, child := range children {
		output := tx.Outputs[i]
		want := child.Fee
		if child.Kind == "manifest" {
			want += DiscoveryMarkerSatoshis
		}
		if output.Satoshis != want || output.LockingScript == nil || !bytes.Equal(output.LockingScript.Bytes(), graph.FundingLock.Bytes()) {
			return fmt.Errorf("fan-out output %d does not fund its child exactly", i)
		}
	}
	if len(tx.Outputs) == len(children)+1 {
		address, err := addrcheck.ParseP2PKHAddress(graph.ChangeAddress)
		if err != nil {
			return errors.New("journal change address is invalid")
		}
		changeLock, err := p2pkh.Lock(address)
		changeOutput := tx.Outputs[len(children)]
		if err != nil || changeOutput.Satoshis == 0 || changeOutput.LockingScript == nil || !bytes.Equal(changeOutput.LockingScript.Bytes(), changeLock.Bytes()) {
			return errors.New("fan-out change output has the wrong locking script")
		}
	}
	return validateActualFee(tx, graph.Transactions[0])
}

func validateChild(tx, fanout *transaction.Transaction, vout int, entry JournalGraphTransaction, media, encoding, filename, discoveryAddress string, spent map[uint32]bool) (BRecord, error) {
	if len(tx.Inputs) != 1 || tx.Inputs[0].SourceTXID == nil || tx.Inputs[0].SourceTXID.String() != fanout.TxID().String() || tx.Inputs[0].SourceTxOutIndex != uint32(vout) {
		return BRecord{}, fmt.Errorf("transaction %s does not spend its own fan-out output", BoundedQuote(entry.Txid))
	}
	if spent[uint32(vout)] {
		return BRecord{}, fmt.Errorf("fan-out output %d is spent twice", vout)
	}
	spent[uint32(vout)] = true
	source := tx.Inputs[0].SourceTxOutput()
	wantSource := fanout.Outputs[vout]
	if source == nil || source.Satoshis != wantSource.Satoshis || source.LockingScript == nil || !bytes.Equal(source.LockingScript.Bytes(), wantSource.LockingScript.Bytes()) {
		return BRecord{}, fmt.Errorf("transaction %s EF source does not match the fan-out", BoundedQuote(entry.Txid))
	}
	record, err := journalBRecord(tx, media, encoding, discoveryAddress)
	if err != nil {
		return BRecord{}, err
	}
	if string(record.Filename) != filename {
		return BRecord{}, fmt.Errorf("transaction filename %s does not match %s", BoundedQuote(string(record.Filename)), BoundedQuote(filename))
	}
	if err := validateActualFee(tx, entry); err != nil {
		return BRecord{}, err
	}
	return record, nil
}

func journalBRecord(tx *transaction.Transaction, media, encoding, discoveryAddress string) (BRecord, error) {
	wantOutputs := 1
	if discoveryAddress != "" {
		wantOutputs = 2
	}
	if len(tx.Inputs) != 1 || len(tx.Outputs) != wantOutputs || tx.Outputs[0].Satoshis != 0 {
		return BRecord{}, errors.New("data transaction has unexpected inputs or outputs")
	}
	if discoveryAddress != "" {
		lock, err := mainnetP2PKHLock(discoveryAddress)
		marker := tx.Outputs[1]
		if err != nil || marker.Satoshis != DiscoveryMarkerSatoshis || marker.LockingScript == nil || !bytes.Equal(marker.LockingScript.Bytes(), lock.Bytes()) {
			return BRecord{}, errors.New("manifest discovery output is invalid")
		}
	}
	record, err := FindSingleB(tx.Bytes(), media, encoding)
	if err != nil {
		return BRecord{}, err
	}
	if string(record.MediaType) != media || string(record.Encoding) != encoding {
		return BRecord{}, errors.New("data transaction has the wrong B media type or encoding")
	}
	return record, nil
}

func validateBuildBinaryOrder(binaries []ManifestBinary) error {
	last := -1
	for _, binary := range binaries {
		index := -1
		switch binary.Name {
		case "anvil-linux-amd64":
			index = 0
		case "anvil-linux-arm64":
			index = 1
		}
		if index < 0 || index <= last {
			return errors.New("manifest binaries do not follow publish build order")
		}
		last = index
	}
	return nil
}
