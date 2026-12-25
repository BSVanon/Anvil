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
	"github.com/BSVanon/Anvil/internal/spendwatch"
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
	p, err := offlineAdvertPoster(cfg, chain, proofs, logger, topic[0])
	if err != nil {
		return err
	}
	var nw *wallet.NodeWallet
	defer func() {
		if nw != nil {
			nw.Close()
		}
	}()
	openWallet := func() error {
		if nw != nil {
			return nil
		}
		var err error
		nw, err = wallet.OpenAdvertRecovery(cfg.Identity.WIF, filepath.Join(cfg.Node.DataDir, "wallet"), chain, logger)
		return err
	}
	if nodepost.RecoveryCoinFreed(cfg.Node.DataDir, topic[0]) {
		fmt.Fprintln(os.Stderr, nodepost.ErrCoinFreed)
	}
	txid, err := p.ReplaceOfflineChecked(ctx, lock, topic[0], func(ctx context.Context, original nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		if err := openWallet(); err != nil {
			return nil, err
		}
		return nw.PrepareAdvertReplacement(cfg.Identity.WIF)(ctx, original, previous, resuming)
	}, func(ctx context.Context, original nodepost.Candidate) bool {
		return openWallet() == nil && nw.AdvertOriginalHolds(ctx, original)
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

// offlineChain is the part of the header store offline recovery reads.
type offlineChain interface {
	nodepost.PostingHeaders
	spv.HeaderLookup
}

func offlineAdvertPoster(cfg *config.Config, chain offlineChain, proofs *spv.ProofStore, logger *slog.Logger, topic string) (*nodepost.Poster, error) {
	local := nodePostProofs{local: proofs, headers: chain}
	deps := nodepost.Dependencies{Headers: chain, Proofs: local}
	p := nodepost.Open(cfg.Node.DataDir, cfg.Wallet.NodePostAlarmBlocks, deps)
	entry, pending, err := p.Status(topic)
	// A fresh run and a rerun from a marker check every input against the
	// same read-only proof and spent-status sources as the daemon. A failed
	// status read still gets them; without them the poster refuses.
	if !nodepost.RecoveryInterrupted(cfg.Node.DataDir) && err == nil && (!pending || entry.Replacement != "") {
		return p, nil
	}
	spends, fetcher, err := offlineSpendChecker(cfg, chain, proofs, logger)
	if err != nil {
		return nil, nodepost.ErrReplacement
	}
	local.fetcher = fetcher
	deps.Proofs, deps.Spends, deps.Status = local, spends, offlineStatus{fetcher: fetcher, notice: os.Stderr}
	return nodepost.Open(cfg.Node.DataDir, cfg.Wallet.NodePostAlarmBlocks, deps), nil
}

// offlineStatus is offline eligibility's one status check of the original:
// spv's OriginalStatus over the configured-only sources, by journal txid,
// including every mined sighting the run's fetcher recorded.
// A verdict other than clean writes one line to notice naming its refusal
// code, so a rerun whose refusal ends in another code (the key-only rewrite's
// nodepost_offline_recovery_required) still tells the operator the cause.
type offlineStatus struct {
	fetcher *spv.ProofFetcher
	notice  io.Writer
}

func (s offlineStatus) OriginalStatus(ctx context.Context, txid string) nodepost.OriginalStatus {
	verdict, cause := nodepost.StatusUnavailable, nodepost.ErrStatusUnavailable
	switch s.fetcher.OriginalStatus(ctx, txid) {
	case spv.StatusMinedReported:
		verdict, cause = nodepost.StatusMinedReported, nodepost.ErrReportedMined
	case spv.StatusClean:
		return nodepost.StatusClean
	}
	if s.notice != nil {
		fmt.Fprintln(s.notice, "original status check:", cause)
	}
	return verdict
}

// offlineSpendChecker asks every configured provider fresh through
// CheckUnspentEverywhere. Without a proof store, every proof lookup is a
// miss, so a claimed spend is still verified through the status path. Every
// lookup goes only to the enabled sources at their configured URLs: ARC when
// [arc] is enabled, and the [providers] order (status and height through its
// whatsonchain entry only).
func offlineSpendChecker(cfg *config.Config, chain offlineChain, proofs *spv.ProofStore, logger *slog.Logger) (*spendwatch.Watcher, *spv.ProofFetcher, error) {
	folder, providers, fetcher, err := buildConfiguredTxSources(cfg, configuredARCClient(cfg), chain, logger)
	if err != nil {
		return nil, nil, err
	}
	// One fetcher per run: every status answer it sees in this attempt, the
	// proof lookups' included, counts toward the original's status check.
	fetcher.RecordMinedSightings()
	var stored proofReader = missingProofs{}
	if proofs != nil {
		stored = proofs
	}
	spends := newSpendVerification(stored, fetcher, chain, folder, providers)
	return newSpentRouteWiring(cfg.Spent, spends, logger).checker, fetcher, nil
}

type missingProofs struct{}

func (missingProofs) GetBEEF(string) ([]byte, error) { return nil, errors.New("proof not stored") }
