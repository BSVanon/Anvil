package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

const nodePostDoctorID = nodepost.DoctorID

func (rt *nodeRuntime) lockAdvertDataDir(cfg *config.Config) {
	if cfg.Identity.WIF == "" {
		return
	}
	dir := cfg.Node.DataDir
	if err := os.MkdirAll(dir, 0700); err != nil {
		fatal(nodepost.ErrNotWritten.Error())
	}
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		fatal(err.Error())
	}
	rt.addCleanup(lock.Close)
}

func nodePostRecoveryInterrupted(dir string) bool {
	return nodepost.RecoveryInterrupted(dir)
}

type nodePostProofs struct {
	local   *spv.ProofStore
	fetcher *spv.ProofFetcher
	headers chaintracker.ChainTracker
}

func (p nodePostProofs) FetchBEEFQuiet(ctx context.Context, txid string) ([]byte, string, error) {
	if p.local != nil {
		if beef, err := p.local.GetBEEF(txid); err == nil {
			tx, err := transaction.NewTransactionFromBEEF(beef)
			if err == nil && tx.TxID().String() == txid && tx.MerklePath != nil {
				if valid, err := tx.MerklePath.Verify(ctx, tx.TxID(), p.headers); err == nil && valid {
					return beef, "local", nil
				}
			}
		}
	}
	if p.fetcher == nil {
		return nil, "", nil
	}
	return p.fetcher.FetchBEEFQuiet(ctx, txid)
}

func (rt *nodeRuntime) wireNodePost(nw *wallet.NodeWallet, spends *spendVerification, fetcher *spv.ProofFetcher) {
	deps := nodepost.Dependencies{}
	if nw != nil && rt.headerStore != nil && rt.broadcaster != nil && fetcher != nil {
		deps = nodepost.Dependencies{
			Headers: rt.headerStore, Proofs: nodePostProofs{local: rt.proofStore, fetcher: fetcher, headers: rt.headerStore},
			Spends:      newSpentRouteWiring(rt.cfg.Spent, spends, rt.logger).checker,
			Broadcaster: wallet.AdvertBroadcaster{Broadcaster: rt.broadcaster, Verify: rt.automaticAdvertProofs(spends, fetcher).verify, Wallet: nw}, Wallet: nw,
		}
	}
	p := nodepost.Open(rt.cfg.Node.DataDir, rt.cfg.Wallet.NodePostAlarmBlocks, deps)
	rt.nodePoster = p
	if nw != nil {
		nw.SetNodePoster(p)
	}
	if deps.Wallet == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	rt.addCleanup(func() { cancel(); <-done })
}

func (rt *nodeRuntime) automaticAdvertProofs(spends *spendVerification, fetcher *spv.ProofFetcher) advertFundingProofs {
	if rt.headerStore == nil || spends == nil || fetcher == nil {
		return advertFundingProofs{}
	}
	return advertFundingProofs{
		headers: rt.headerStore,
		proofs:  nodePostProofs{local: rt.proofStore, fetcher: fetcher, headers: rt.headerStore},
		spends:  newSpentRouteWiring(rt.cfg.Spent, spends, rt.logger).checker,
	}
}

func (rt *nodeRuntime) nodePostDoctor() []doctor.Result {
	if rt.nodePoster == nil {
		return nil
	}
	if rt.headerStore == nil {
		return rt.nodePoster.DoctorUnknownTip()
	}
	return rt.nodePoster.Doctor(rt.headerStore.Tip())
}

func cliNodePostDoctor(cfg *config.Config) []doctor.Result {
	if cfg.Identity.WIF == "" {
		return nil
	}
	var results []doctor.Result
	if nodepost.NeedsPostingDoctor(cfg.Node.DataDir) {
		apiURL := fmt.Sprintf("http://127.0.0.1%s", normalizePort(cfg.Node.APIListen))
		response := doctorReportAdminGet(apiURL+"/admin/doctor", cfg.API.AuthToken)
		results = doctorOperatorResults(response)
		if response == nil {
			results = offlineNodePostDoctor(cfg)
		}
	} else if nodePostRecoveryInterrupted(cfg.Node.DataDir) {
		results = offlineNodePostDoctor(cfg)
	}
	var rows []doctor.Result
	for _, result := range results {
		if result.ID == nodePostDoctorID {
			safe, ok := doctor.SanitizeResult(result)
			if ok {
				rows = append(rows, safe)
			}
		}
	}
	return rows
}

func offlineNodePostDoctor(cfg *config.Config) []doctor.Result {
	p := nodepost.Open(cfg.Node.DataDir, cfg.Wallet.NodePostAlarmBlocks, nodepost.Dependencies{})
	tip, err := headers.ReadStoredTip(filepath.Join(cfg.Node.DataDir, "headers"))
	if err != nil {
		return p.DoctorUnknownTip()
	}
	return p.Doctor(tip)
}

func printNodePostDoctor(results []doctor.Result) int {
	issues := 0
	for _, result := range results {
		if result.ID == nodepost.DoctorID {
			warn("%s", result.Summary)
			issues++
		}
	}
	return issues
}
