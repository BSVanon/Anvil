package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/wallet"
)

func walletReplaceAdvert(args []string) error {
	flags := newWalletFlags("replace-advert")
	topic, err := parseWalletArgs(flags.fs, args)
	if err != nil {
		return err
	}
	if len(topic) != 1 {
		return errors.New("usage: anvil wallet replace-advert TOPIC [-config PATH] [-json]")
	}
	loadEnvFile(*flags.configPath)
	cfg, err := config.Load(*flags.configPath)
	if err != nil {
		return errors.New("nodepost_config_unavailable")
	}
	if cfg.Identity.WIF == "" {
		return nodepost.ErrReplacement
	}
	lock, err := nodepost.LockDataDir(cfg.Node.DataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := chainnet.CheckDataDir(cfg.Node.DataDir, cfg.BSV.ChainNetwork(), false); err != nil {
		return errors.New("nodepost_headers_unavailable")
	}
	chain, err := headers.NewStoreForNetwork(filepath.Join(cfg.Node.DataDir, "headers"), cfg.BSV.ChainNetwork())
	if err != nil {
		return errors.New("nodepost_headers_unavailable")
	}
	defer chain.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	proofPath := filepath.Join(cfg.Node.DataDir, "proofs")
	var proofs *spv.ProofStore
	if _, err := os.Lstat(proofPath); !errors.Is(err, os.ErrNotExist) {
		proofs, err = spv.OpenStoredProofs(proofPath)
		if err != nil {
			return errors.New("nodepost_proofs_unavailable")
		}
		defer proofs.Close()
	}
	p := nodepost.Open(cfg.Node.DataDir, cfg.Wallet.NodePostAlarmBlocks, nodepost.Dependencies{
		Headers: chain, Proofs: nodePostProofs{local: proofs, headers: chain},
	})
	var nw *wallet.NodeWallet
	defer func() {
		if nw != nil {
			nw.Close()
		}
	}()
	if nodepost.RecoveryCoinFreed(cfg.Node.DataDir, topic[0]) {
		fmt.Fprintln(os.Stderr, nodepost.ErrCoinFreed)
	}
	txid, err := p.ReplaceOffline(ctx, lock, topic[0], func(ctx context.Context, original nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		nw, err = wallet.OpenAdvertRecovery(cfg.Identity.WIF, filepath.Join(cfg.Node.DataDir, "wallet"), chain, logger)
		if err != nil {
			return nil, err
		}
		return nw.PrepareAdvertReplacement(cfg.Identity.WIF)(ctx, original, previous, resuming)
	})
	if err != nil {
		return err
	}
	if *flags.jsonOut {
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"txid": txid})
	}
	fmt.Fprintln(os.Stdout, txid)
	return nil
}
