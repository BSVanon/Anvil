package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/nodepost"
)

const dropImportUsage = "usage: anvil advert drop-import TXID [-config PATH] [-json]"

type droppedImport struct {
	TxID          string    `json:"txid"`
	Topics        []string  `json:"topics"`
	LocalAdmitted bool      `json:"local_admitted"`
	Trackers      []string  `json:"trackers"`
	FirstSeen     time.Time `json:"first_seen"`
	Dropped       bool      `json:"dropped"`
}

// runAdvertDropImport removes one imported entry whose names could not be
// read. It refuses while the daemon holds the data directory and never opens
// the wallet.
func runAdvertDropImport(flags walletFlags, args []string, stdout io.Writer) error {
	positional, err := parseWalletArgs(flags.fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 || !validDropTxID(positional[0]) {
		return errors.New(dropImportUsage)
	}
	txid := positional[0]
	loadEnvFile(*flags.configPath)
	cfg, err := config.Load(*flags.configPath)
	if err != nil {
		return errors.New("nodepost_config_unavailable")
	}
	lock, err := nodepost.LockDataDir(cfg.Node.DataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	p := nodepost.Open(cfg.Node.DataDir, cfg.Wallet.NodePostAlarmBlocks, nodepost.Dependencies{})
	// A leftover v3.10.1 file would import the entry again at the next start.
	if err := p.MigrateLegacyDelivery(); err != nil {
		return err
	}
	var shown droppedImport
	err = p.DropImport(lock, txid, func(e nodepost.Entry) error {
		shown = droppedImport{TxID: e.Outcome, Topics: e.Legacy.Topics, LocalAdmitted: e.LocalAdmitted,
			Trackers: []string{}, FirstSeen: e.FirstSeen}
		for _, tracker := range e.Trackers {
			shown.Trackers = append(shown.Trackers, tracker.URL)
		}
		if *flags.jsonOut {
			return nil
		}
		_, err := fmt.Fprintf(stdout, "Imported advertisement %s\n  names: could not be read\n  topics: %s\n  admitted locally: %v\n  undelivered trackers: %s\n  first seen: %s\n",
			shown.TxID, strings.Join(shown.Topics, ", "), shown.LocalAdmitted, dropTrackerList(shown.Trackers), shown.FirstSeen.Format(time.RFC3339))
		return err
	})
	if err != nil {
		return err
	}
	shown.Dropped = true
	if *flags.jsonOut {
		return json.NewEncoder(stdout).Encode(shown)
	}
	_, err = fmt.Fprintln(stdout, "Dropped from the advert journal; the wallet is unchanged")
	return err
}

func validDropTxID(value string) bool {
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == 32 && value == strings.ToLower(value)
}

func dropTrackerList(urls []string) string {
	if len(urls) == 0 {
		return "none"
	}
	return strings.Join(urls, ", ")
}
