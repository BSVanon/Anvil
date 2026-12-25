package main

// The process's shared transaction sources and its one spend verifier.
// main builds both before the certificate gate, so the gate's spend watch
// has its Verifier and Providers from construction: no Check, the startup
// reconcile's first included, can run without them.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// buildTxSources opens the local transaction folder (optional, off by
// default) and the outside provider list (always configured:
// cfg.Providers.Order defaults to whatsonchain,bananablocks,bitails when
// unset; see internal/config/providers.go), and the main ProofFetcher over
// both. They are shared process-wide, between the content server, every
// spv.ProofFetcher and the spend verifier, so a provider's rate limit and
// Bitails' daily cap are enforced once, not once per call site. See
// internal/txsource.
func buildTxSources(cfg *config.Config, arcClient *txrelay.ARCClient, headerLookup spv.HeaderLookup, logger *slog.Logger) (*txsource.FolderSource, *txsource.Providers, *spv.ProofFetcher, error) {
	return buildTxSourcesFor(cfg, arcClient, headerLookup, logger, false)
}

// buildConfiguredTxSources is buildTxSources limited to the enabled sources
// at their configured URLs: no WhatsOnChain client unless whatsonchain is in
// [providers].order, and a fetcher whose status and height lookups never
// fall back to the public WhatsOnChain default (offline recovery).
func buildConfiguredTxSources(cfg *config.Config, arcClient *txrelay.ARCClient, headerLookup spv.HeaderLookup, logger *slog.Logger) (*txsource.FolderSource, *txsource.Providers, *spv.ProofFetcher, error) {
	return buildTxSourcesFor(cfg, arcClient, headerLookup, logger, true)
}

func buildTxSourcesFor(cfg *config.Config, arcClient *txrelay.ARCClient, headerLookup spv.HeaderLookup, logger *slog.Logger, configuredOnly bool) (*txsource.FolderSource, *txsource.Providers, *spv.ProofFetcher, error) {
	var folder *txsource.FolderSource
	if cfg.Content.TxFolder != "" {
		folder = txsource.NewFolderSource(cfg.Content.TxFolder, cfg.Content.TxFolderMaxBytes, logger)
	}
	policies := txsource.Policies{
		txsource.WhatsOnChain: {RatePerSec: cfg.ContentSources.WhatsOnChain.RatePerSec, Burst: cfg.ContentSources.WhatsOnChain.Burst, RequestTimeout: cfg.ContentSources.WhatsOnChain.RequestTimeoutDuration(), CooldownMin: cfg.ContentSources.WhatsOnChain.CooldownMinDuration(), CooldownMax: cfg.ContentSources.WhatsOnChain.CooldownMaxDuration()},
		txsource.BananaBlocks: {RatePerSec: cfg.ContentSources.BananaBlocks.RatePerSec, Burst: cfg.ContentSources.BananaBlocks.Burst, RequestTimeout: cfg.ContentSources.BananaBlocks.RequestTimeoutDuration(), CooldownMin: cfg.ContentSources.BananaBlocks.CooldownMinDuration(), CooldownMax: cfg.ContentSources.BananaBlocks.CooldownMaxDuration()},
		txsource.Bitails:      {RatePerSec: cfg.ContentSources.Bitails.RatePerSec, Burst: cfg.ContentSources.Bitails.Burst, RequestTimeout: cfg.ContentSources.Bitails.RequestTimeoutDuration(), CooldownMin: cfg.ContentSources.Bitails.CooldownMinDuration(), CooldownMax: cfg.ContentSources.Bitails.CooldownMaxDuration()},
	}
	newProviders := txsource.NewProvidersWithPolicies
	if configuredOnly {
		newProviders = txsource.NewConfiguredProviders
	}
	providers, err := newProviders(cfg.Providers.Order, txsource.URLOverrides{
		WhatsOnChain: cfg.Providers.WhatsOnChainURL,
		BananaBlocks: cfg.Providers.BananaBlocksURL,
		Bitails:      cfg.Providers.BitailsURL,
	}, logger, policies)
	if err != nil {
		return nil, nil, nil, err
	}
	if arcClient != nil {
		arcClient.SetStatusInfoFetcher(func(ctx context.Context, txid string) ([]byte, error) {
			return providers.FetchWhatsOnChainTxInfo(ctx, txid, "")
		})
	}
	fetcher := spv.NewProofFetcher(arcClient, logger)
	fetcher.SetTxFolder(folder)
	fetcher.SetProviders(providers)
	fetcher.SetHeaderLookup(headerLookup)
	if configuredOnly {
		fetcher.SetConfiguredSourcesOnly()
	}
	return folder, providers, fetcher, nil
}

func newGatewayProofFetcher(arcClient *txrelay.ARCClient, logger *slog.Logger, txFolder *txsource.FolderSource, providers *txsource.Providers, headerStore spv.HeaderLookup) *spv.ProofFetcher {
	// A second, separate ProofFetcher (pre-existing: the gateway's
	// tracking source has always used its own instance rather than
	// srv's) — given the same shared folder/providers/header lookup so
	// its fetches get the same sources and process-wide pacing as the
	// main API server's, instead of silently keeping the old
	// ARC+WhatsOnChain-only behavior.
	gatewayProofFetcher := spv.NewProofFetcher(arcClient, logger)
	gatewayProofFetcher.SetTxFolder(txFolder)
	gatewayProofFetcher.SetProviders(providers)
	gatewayProofFetcher.SetHeaderLookup(headerStore)
	return gatewayProofFetcher
}

// rawTxFunc fetches txid's raw transaction.
type rawTxFunc = func(ctx context.Context, txid string) ([]byte, error)

// spendVerification is the process's one spend verifier
// (internal/spendwatch's ScriptVerifier: the check a provider's claimed
// spend must pass before it counts), shared by the certificate gate, the
// gate's spend watch and version tracking's spend watch, with the provider
// list all of them ask.
//
// Its transactions come from the proof store and the tx-status path
// (trackSource), else from a raw-transaction fetch: the content server's
// once main has built it (useContent), until then the transaction folder,
// then the providers. Each is the same size-capped, hash-checked fetch the
// content server itself makes.
type spendVerification struct {
	verify       spendwatch.Verifier
	providers    *txsource.Providers
	source       *trackSource
	transactions *spendwatch.CachedTransactionSource

	folder  *txsource.FolderSource
	content atomic.Pointer[rawTxFunc]
}

func newSpendVerification(proofs proofReader, fetcher proofFetcher, headers chaintracker.ChainTracker, folder *txsource.FolderSource, providers *txsource.Providers) *spendVerification {
	v := &spendVerification{providers: providers, folder: folder}
	v.source = &trackSource{proofs: proofs, fetcher: fetcher, rawTx: v.rawTx, headers: headers}
	v.transactions = spendwatch.NewCachedTransactionSource(v.source)
	v.verify = spendwatch.ScriptVerifier(v.transactions, headers)
	return v
}

func (v *spendVerification) checkSource(ctx context.Context, txid string) (*transaction.Transaction, spendwatch.SourceStatus, error) {
	if v == nil || v.source == nil {
		return nil, "", errors.New("transaction source is unavailable")
	}
	var source spendwatch.TransactionSource = v.source
	if v.transactions != nil {
		source = v.transactions
	}
	tx, err := source.Tx(ctx, txid)
	if err != nil || tx == nil || tx.TxID().String() != txid {
		return nil, "", errors.New("source transaction is unavailable")
	}
	status, err := v.source.txStatus(ctx, txid)
	if err != nil {
		if ctx.Err() != nil {
			return tx, "", ctx.Err()
		}
		return tx, "", nil
	}
	if status == nil || !status.Found {
		return tx, "", nil
	}
	switch {
	case status.Status == "MINED" && status.Mined:
		return tx, spendwatch.SourceMined, nil
	case status.Status == "SEEN_ON_NETWORK":
		return tx, spendwatch.SourceMempool, nil
	default:
		return tx, "", nil
	}
}

// rawTx is the verifier's raw-transaction fetch, resolved at each call.
func (v *spendVerification) rawTx(ctx context.Context, txid string) ([]byte, error) {
	if content := v.content.Load(); content != nil {
		return (*content)(ctx, txid)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txid = strings.ToLower(txid)
	if raw, err := v.folder.FetchRawTx(txid); err == nil {
		return raw, nil
	}
	raw, _, err := v.providers.FetchRawTx(ctx, txid)
	return raw, err
}

// useContent makes fn, the content server's raw-transaction fetch, the
// verifier's from now on.
func (v *spendVerification) useContent(fn rawTxFunc) {
	if v != nil && fn != nil {
		v.content.Store(&fn)
	}
}

// attachSpendVerification hands the verifier the API server's content
// fetch and shows the certificate gate's spend-watch counters in GET
// /status. main calls it as soon as the API server exists.
func attachSpendVerification(srv *api.Server, spends *spendVerification, certWatch *spendwatch.Watcher) {
	spends.useContent(srv.ContentServer().RawTx)
	if certWatch != nil {
		srv.SetSpendWatchStatus("certgate", certWatch.StatusCounters)
	}
}
