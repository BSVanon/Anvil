package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/BSVanon/Anvil/internal/txsource"
)

var (
	ensureTxFolder     = txsource.EnsureFolder
	loadTxFolderInputs = readTxFolderInputs
)

// cmdTxFolder manages the configured transaction folder without requiring a
// running daemon. It intentionally uses the same FolderWriter as the admin
// boundary, so both surfaces have identical validation and outcomes.
func cmdTxFolder(args []string) {
	value, err := runTxFolder(args)
	if err != nil {
		fatal("txfolder: " + err.Error())
	}
	if err := writeTxFolderResult(os.Stdout, value); err != nil {
		fatal("txfolder: " + err.Error())
	}
}

func runTxFolder(args []string) (any, error) {
	if len(args) == 0 {
		return nil, errors.New("usage: anvil txfolder add|check|list [-config path] ...")
	}
	subcommand := args[0]
	fs := flag.NewFlagSet("txfolder "+subcommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	after := fs.String("after", "", "return names after this txid")
	limit := fs.Int("limit", 0, "maximum results (up to 1000)")
	if err := fs.Parse(args[1:]); err != nil {
		return nil, err
	}
	cfg, err := loadTxFolderConfig(*configPath)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if cfg.Content.TxFolder == "" {
		return nil, txsource.ErrFolderOutsideDataDir
	}
	if err := ensureTxFolder(cfg.Content.TxFolder, cfg.Node.DataDir); err != nil {
		return nil, err
	}
	w := txsource.NewFolderWriter(cfg.Content.TxFolder, cfg.Content.TxFolderMaxBytes, uint64(cfg.Content.TxFolderMinFreeBytes))

	switch subcommand {
	case "add":
		if *after != "" || *limit != 0 || len(fs.Args()) == 0 {
			return nil, errors.New("usage: anvil txfolder add [-config path] FILE...")
		}
		items, refusals, err := loadTxFolderInputs(fs.Args(), cfg.Content.TxFolderMaxBytes)
		if err != nil {
			return nil, err
		}
		if refusals != nil {
			return refusals, nil
		}
		return w.PutBatch(items, nil)
	case "check":
		if *after != "" || *limit != 0 || len(fs.Args()) != 1 {
			return nil, errors.New("usage: anvil txfolder check [-config path] TXID")
		}
		return w.Check(fs.Args()[0])
	case "list":
		if len(fs.Args()) != 0 {
			return nil, errors.New("usage: anvil txfolder list [-config path] [--after TXID] [--limit N]")
		}
		return w.List(*after, *limit)
	default:
		return nil, errors.New("usage: anvil txfolder add|check|list [-config path] ...")
	}
}

func writeTxFolderResult(dst io.Writer, value any) error {
	encoder := json.NewEncoder(dst)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}
