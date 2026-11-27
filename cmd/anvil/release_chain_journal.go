package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

type publishJournal struct {
	Tag            string                         `json:"tag"`
	Rate           uint64                         `json:"sat_per_kb"`
	FundingTxid    string                         `json:"funding_txid"`
	FundingAddress string                         `json:"funding_address"`
	ChangeAddress  string                         `json:"change_address"`
	ReleaseDir     string                         `json:"release_dir"`
	ConfigPath     string                         `json:"config_path"`
	Funding        []releasechain.FundingOutpoint `json:"funding_outpoints"`
	Transactions   []journalTransaction           `json:"transactions"`
	ManifestTxid   string                         `json:"manifest_txid"`
}
type journalTransaction struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	RawHex string `json:"raw_hex"`
	EFHex  string `json:"ef_hex"`
	Txid   string `json:"txid"`
	Fee    uint64 `json:"fee"`
	State  string `json:"state"`
}

func journalFromBuild(tag string, rate uint64, fundingTxid, fundingAddress, changeAddress, releaseDir, configPath string, built *releasechain.BuildResult) publishJournal {
	j := publishJournal{Tag: tag, Rate: rate, FundingTxid: fundingTxid, FundingAddress: fundingAddress, ChangeAddress: changeAddress, ReleaseDir: releaseDir, ConfigPath: configPath, Funding: built.Funding, ManifestTxid: built.ManifestTxid}
	for _, tx := range built.Transactions {
		j.Transactions = append(j.Transactions, journalTransaction{tx.Kind, tx.Name, tx.RawHex, tx.EFHex, tx.Txid, tx.Fee, "pending"})
	}
	return j
}

func loadJournal(path string) (*publishJournal, error) {
	raw, err := readCapped(path, 64<<20)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var journal publishJournal
	if err := dec.Decode(&journal); err != nil {
		return nil, fmt.Errorf("read publish journal: %w", err)
	}
	if journal.Tag == "" || journal.Rate == 0 || journal.ManifestTxid == "" || len(journal.Transactions) == 0 {
		return nil, errors.New("publish journal is incomplete")
	}
	for _, tx := range journal.Transactions {
		if tx.State != "pending" && tx.State != "accepted" {
			return nil, fmt.Errorf("journal transaction %s has invalid state", tx.Txid)
		}
		if _, err := hex.DecodeString(tx.RawHex); err != nil {
			return nil, errors.New("journal has invalid raw transaction hex")
		}
		if _, err := hex.DecodeString(tx.EFHex); err != nil {
			return nil, errors.New("journal has invalid EF transaction hex")
		}
	}
	return &journal, nil
}

func writeJournal(path string, journal *publishJournal) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".publish-journal-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	keep = true
	return nil
}

type submitRelease func(context.Context, []byte) (*txrelay.ARCResponse, error)

func broadcastJournal(ctx context.Context, path string, journal *publishJournal, submit submitRelease, backoff time.Duration) error {
	if submit == nil {
		return errors.New("release broadcaster is nil")
	}
	for i := range journal.Transactions {
		tx := &journal.Transactions[i]
		if tx.State == "accepted" {
			continue
		}
		ef, err := hex.DecodeString(tx.EFHex)
		if err != nil {
			return err
		}
		accepted := false
		last := "no answer"
		for attempt := 1; attempt <= 3; attempt++ {
			response, submitErr := submit(ctx, ef)
			bound := submitErr == nil && response != nil && response.TxID == tx.Txid
			if bound && (response.Status == "SEEN_ON_NETWORK" || response.Status == "MINED") {
				accepted = true
				break
			}
			if bound && response.Status == "REJECTED" {
				return fmt.Errorf("broadcast %s refused: status %q", tx.Name, response.Status)
			}
			var httpErr *txrelay.ARCHTTPError
			if errors.As(submitErr, &httpErr) && httpErr.Refused() {
				return fmt.Errorf("broadcast %s refused: %w", tx.Name, submitErr)
			}
			// Anything else, such as an error or a status that is not final
			// (STORED, UNKNOWN), is ambiguous: the transaction may still reach
			// the network, so it stays pending and is tried again.
			switch {
			case submitErr != nil:
				last = submitErr.Error()
			case response == nil:
				last = "an empty answer"
			default:
				last = fmt.Sprintf("status %q for txid %q", response.Status, response.TxID)
			}
			if attempt < 3 && backoff > 0 {
				timer := time.NewTimer(backoff * time.Duration(1<<(attempt-1)))
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
		if !accepted {
			return fmt.Errorf("broadcast %s remained ambiguous (last answer: %s); run the same command again to resume", tx.Name, last)
		}
		tx.State = "accepted"
		if err := writeJournal(path, journal); err != nil {
			return err
		}
	}
	return nil
}
