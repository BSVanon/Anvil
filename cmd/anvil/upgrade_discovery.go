package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/publicerr"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

const chainDiscoveryTimeout = 5 * time.Minute
const maxRootSettingsOverlayBytes int64 = 1 << 20

const (
	upgradeDiscoveryConfigValid            = "valid"
	upgradeDiscoveryConfigInvalidDefaulted = "invalid_defaulted"
)

var (
	errChainDiscoveryConflict = publicerr.New("chain discovery found conflicting signed manifests for its highest version")
	errChainDiscoveryEmpty    = publicerr.New("chain discovery found no valid signed release")
)

type latestDiscoveryDeps struct {
	automatic bool
	hosted    func() (autoLatestRelease, error)
	chain     func() (autoLatestRelease, error)
}

// discoverySourceFailure is one release source's failure.
type discoverySourceFailure struct {
	source string
	err    error
}

// discoverySourcesFailedError is returned when every release source failed. It
// names each source and its reason, and unwraps to each source's error, so
// errors.Is and errors.As still see them.
type discoverySourcesFailedError struct {
	failures []discoverySourceFailure
}

func (e *discoverySourcesFailedError) Error() string {
	parts := make([]string, 0, len(e.failures))
	for _, failure := range e.failures {
		parts = append(parts, failure.source+": "+failure.err.Error())
	}
	return "every release source failed (" + strings.Join(parts, "; ") + ")"
}

func (e *discoverySourcesFailedError) Unwrap() []error {
	errs := make([]error, 0, len(e.failures))
	for _, failure := range e.failures {
		errs = append(errs, failure.err)
	}
	return errs
}

// automaticDiscoveryDiagnostic names each attempted source without forwarding
// its upstream response or transport error text to the journal.
func automaticDiscoveryDiagnostic(err error) string {
	var sources *discoverySourcesFailedError
	if !errors.As(err, &sources) {
		return upgradeDiagnostic("resolve latest release", err)
	}
	reasons := make([]string, 0, len(sources.failures))
	for _, failure := range sources.failures {
		reason := publicerr.Message(failure.err, "discovery request failed")
		if isHTTPStatus(failure.err, http.StatusTooManyRequests) {
			reason = "discovery rate limit exceeded"
		}
		reasons = append(reasons, failure.source+": "+upgradeDiagnostic(reason, failure.err))
	}
	return "resolve latest release (" + strings.Join(reasons, "; ") + ")"
}

func automaticDiscoverySourceError(source string, err error) error {
	if err == nil {
		return nil
	}
	return &discoverySourcesFailedError{failures: []discoverySourceFailure{{source: source, err: err}}}
}

func resolveByDiscovery(mode string, deps latestDiscoveryDeps) (autoLatestRelease, error) {
	switch mode {
	case config.UpgradeDiscoveryHosted:
		release, err := deps.hosted()
		if deps.automatic {
			err = automaticDiscoverySourceError("hosted", err)
		}
		return release, err
	case config.UpgradeDiscoveryChain:
		release, err := deps.chain()
		if deps.automatic {
			err = automaticDiscoverySourceError("chain", err)
		}
		return release, err
	case config.UpgradeDiscoveryHostedThenChain:
		release, hostedErr := deps.hosted()
		if hostedErr == nil {
			return release, nil
		}
		release, chainErr := deps.chain()
		if chainErr == nil {
			return release, nil
		}
		// Keep what the chain lookup returned alongside its error (a status
		// report), but name both sources: the hosted failure must not be
		// hidden behind the chain's.
		return release, &discoverySourcesFailedError{failures: []discoverySourceFailure{
			{source: "hosted", err: hostedErr}, {source: "chain", err: chainErr},
		}}
	default:
		return autoLatestRelease{}, errors.New("invalid upgrade discovery mode")
	}
}

func loadUpgradeConfiguration(path string) (*config.Config, error) {
	if path == "" {
		return config.Parse(nil)
	}
	return config.Load(path)
}

// loadRootUpgradeConfiguration treats a node configuration as untrusted. A
// malformed daemon-writable file cannot feed its raw parse error into root's
// status and cannot prevent the compiled defaults from being used.
func loadRootUpgradeConfiguration(target autoServiceTarget, scope updatepolicy.RootScope) (*config.Config, string, error) {
	if target.ConfigPath == "" {
		cfg, err := config.Parse(nil)
		return cfg, upgradeDiscoveryConfigValid, err
	}
	expectedOverlay := filepath.Join(target.DataDir, settings.OverlayFileName)
	cfg, overlayValid, err := config.LoadWithOverlayReader(target.ConfigPath, func(path string) ([]byte, error) {
		if filepath.Clean(path) != expectedOverlay {
			return nil, updatepolicy.ErrUnsafeDataDirectory
		}
		return scope.ReadDaemonFile(target.DataDir, settings.OverlayFileName, target.UID, target.GID, maxRootSettingsOverlayBytes)
	})
	if err == nil {
		status := upgradeDiscoveryConfigValid
		if !overlayValid {
			status = upgradeDiscoveryConfigInvalidDefaulted
		}
		return cfg, status, nil
	}
	defaults, defaultErr := config.Parse(nil)
	if defaultErr != nil {
		return nil, "", errors.New("default upgrade discovery configuration is invalid")
	}
	return defaults, upgradeDiscoveryConfigInvalidDefaulted, nil
}

func resolveLatestAutoReleaseFromConfig(target autoServiceTarget, current string, scope updatepolicy.RootScope) (autoLatestRelease, error) {
	cfg, configStatus, err := loadRootUpgradeConfiguration(target, scope)
	if err != nil {
		return autoLatestRelease{}, err
	}
	artifacts := productionUpgradeArtifactDeps()
	release, discoveryErr := resolveByDiscovery(cfg.Upgrade.Discovery, latestDiscoveryDeps{
		automatic: true,
		hosted: func() (autoLatestRelease, error) {
			release, hostedErr := resolveLatestAutoRelease()
			if cfg.Upgrade.Discovery == config.UpgradeDiscoveryHosted {
				return release, hostedErr
			}
			if hostedErr != nil {
				return autoLatestRelease{}, hostedErr
			}
			if _, hostedErr = inspectReleaseSignature(release.Target, artifacts); hostedErr != nil {
				return autoLatestRelease{}, hostedErr
			}
			return release, nil
		},
		chain: func() (autoLatestRelease, error) {
			return resolveChainLatest(cfg, current, true)
		},
	})
	release.DiscoveryConfigStatus = configStatus
	return release, discoveryErr
}

func resolveLatestManualRelease(path, current string) (autoLatestRelease, error) {
	cfg, err := loadUpgradeConfiguration(path)
	if err != nil {
		return autoLatestRelease{}, err
	}
	artifacts := productionUpgradeArtifactDeps()
	hosted := func() (autoLatestRelease, error) {
		target, hostedErr := resolveReleaseAt("latest", binaryName(), githubAPI, githubDL, artifacts.metadataHTTPClient())
		return autoLatestRelease{Target: target, Source: "hosted"}, hostedErr
	}
	if cfg.Upgrade.Discovery == config.UpgradeDiscoveryHosted {
		return hosted()
	}
	return resolveByDiscovery(cfg.Upgrade.Discovery, latestDiscoveryDeps{
		hosted: func() (autoLatestRelease, error) {
			release, hostedErr := hosted()
			if hostedErr != nil {
				return autoLatestRelease{}, hostedErr
			}
			if _, hostedErr = inspectReleaseSignature(release.Target, artifacts); hostedErr != nil {
				return autoLatestRelease{}, hostedErr
			}
			return release, nil
		},
		chain: func() (autoLatestRelease, error) {
			return resolveChainLatest(cfg, current, false)
		},
	})
}

// errChainDiscoveryOff is the fixed answer of chain discovery with no
// discovery address, which only a testnet node can have: releases are marked
// on mainnet, and testnet has no release discovery address.
var errChainDiscoveryOff = publicerr.New("chain release discovery is off: upgrade.discovery_address is empty")

func resolveChainLatest(cfg *config.Config, current string, automatic bool) (autoLatestRelease, error) {
	if cfg.Upgrade.DiscoveryAddress == "" {
		return autoLatestRelease{}, errChainDiscoveryOff
	}
	providers, err := upgradeDiscoveryProviders(cfg)
	if err != nil {
		return autoLatestRelease{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), chainDiscoveryTimeout)
	defer cancel()
	report, err := releasechain.DiscoverRelease(ctx, cfg.Upgrade.DiscoveryAddress, normalizedCurrentVersion(current), providers, providers, anvilrelease.Verify)
	if err != nil {
		return autoLatestRelease{}, err
	}
	if automatic {
		printChainDiscovery(report)
	}
	switch report.Status {
	case releasechain.DiscoveryStatusConflict:
		return autoLatestRelease{Source: "chain", Discovery: report}, errChainDiscoveryConflict
	case releasechain.DiscoveryStatusSelected, releasechain.DiscoveryStatusNoUpdate:
	case releasechain.DiscoveryStatusNotFound:
		return autoLatestRelease{Source: "chain", Discovery: report}, errChainDiscoveryEmpty
	default:
		return autoLatestRelease{}, errors.New("chain discovery returned an invalid status")
	}
	target := releaseTarget{tag: report.Version, binaryName: binaryName(), manifestTxid: report.ManifestTxid,
		chainVerifyDeps: chainVerifyDeps{fetcher: providers, verify: anvilrelease.Verify}}
	release := autoLatestRelease{Target: target, Source: "chain", Discovery: report}
	if !automatic {
		return release, nil
	}
	return resolveAutomaticChainTime(ctx, providers, release)
}

func resolveAutomaticChainTime(ctx context.Context, providers *txsource.Providers, release autoLatestRelease) (autoLatestRelease, error) {
	publishedAt, err := chainManifestTime(ctx, providers, release.Target.manifestTxid)
	if err != nil {
		return release, err
	}
	release.PublishedAt = publishedAt.UTC().Format(time.RFC3339)
	release.ServerDate = release.Discovery.ServerDate
	return release, nil
}

func normalizedCurrentVersion(current string) string {
	if len(current) > 0 && current[0] != 'v' {
		return "v" + current
	}
	return current
}

func upgradeDiscoveryProviders(cfg *config.Config) (*txsource.Providers, error) {
	overrides := txsource.URLOverrides{
		WhatsOnChain: cfg.Providers.WhatsOnChainURL,
		BananaBlocks: cfg.Providers.BananaBlocksURL,
		Bitails:      cfg.Providers.BitailsURL,
	}
	for _, endpoint := range cfg.ARC.Broadcasters {
		if endpoint.Kind == txrelay.BroadcasterWhatsOnChain {
			overrides.WhatsOnChain, overrides.WhatsOnChainAPIKey = endpoint.URL, endpoint.APIKey
			break
		}
	}
	policies := txsource.Policies{
		txsource.WhatsOnChain: providerPolicy(cfg.ContentSources.WhatsOnChain),
		txsource.BananaBlocks: providerPolicy(cfg.ContentSources.BananaBlocks),
		txsource.Bitails:      providerPolicy(cfg.ContentSources.Bitails),
	}
	return txsource.NewProvidersWithPolicies(cfg.Providers.Order, overrides, slog.Default(), policies)
}

func providerPolicy(c config.ContentSourceConfig) txsource.SourcePolicy {
	return txsource.SourcePolicy{RatePerSec: c.RatePerSec, Burst: c.Burst, RequestTimeout: c.RequestTimeoutDuration(), CooldownMin: c.CooldownMinDuration(), CooldownMax: c.CooldownMaxDuration()}
}

func chainManifestTime(ctx context.Context, providers *txsource.Providers, txid string) (time.Time, error) {
	body, err := providers.FetchWhatsOnChainTxInfo(ctx, txid, "")
	if err != nil {
		return time.Time{}, fmt.Errorf("read selected manifest confirmation: %w", err)
	}
	var reply struct {
		BlockTime int64 `json:"blocktime"`
	}
	if json.Unmarshal(body, &reply) != nil || reply.BlockTime <= 0 {
		return time.Time{}, errors.New("selected manifest confirmation time is unavailable")
	}
	return time.Unix(reply.BlockTime, 0), nil
}

func printChainDiscovery(report releasechain.DiscoveryResult) {
	bound := report.IncompleteBound
	if !report.Incomplete {
		bound = "none"
	} else if bound == "" {
		bound = "unknown_bound"
	}
	fmt.Fprintf(os.Stdout, "  discovery source: %s\n  discovery status: %s\n  manifest: %s %s\n  scan: %d entries, oldest height %d, indexer tip %d, incomplete=%t, incomplete_bound=%s\n", report.Source, report.Status, report.Version, report.ManifestTxid, report.EntryCount, report.OldestHeight, report.IndexerTip, report.Incomplete, bound)
	keys := make([]string, 0, len(report.SkipCounts))
	for code := range report.SkipCounts {
		keys = append(keys, code)
	}
	sort.Strings(keys)
	for _, code := range keys {
		fmt.Fprintf(os.Stdout, "  skipped %s: %d\n", code, report.SkipCounts[code])
	}
}
