package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func rootConfigFixture(t *testing.T, contents string) (autoServiceTarget, updatepolicy.RootScope) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "node.toml")
	contents = "[node]\ndata_dir = \"" + dataDir + "\"\n" + contents
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	target := autoServiceTarget{ConfigPath: path, DataDir: dataDir, UID: os.Geteuid()}
	return target, updatepolicy.RootScope{Path: root, UID: os.Geteuid()}
}

func TestUpgradeDiscoverySourceOrder(t *testing.T) {
	hosted := autoLatestRelease{Target: releaseTarget{tag: "v3.9.0"}, Source: "hosted"}
	chain := autoLatestRelease{Target: releaseTarget{tag: "v3.8.9"}, Source: "chain"}
	t.Run("hosted failure falls back", func(t *testing.T) {
		chainCalls := 0
		got, err := resolveByDiscovery(config.UpgradeDiscoveryHostedThenChain, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) { return autoLatestRelease{}, errors.New("unverifiable") },
			chain:  func() (autoLatestRelease, error) { chainCalls++; return chain, nil },
		})
		if err != nil || got.Source != "chain" || chainCalls != 1 {
			t.Fatalf("got=%+v chainCalls=%d err=%v", got, chainCalls, err)
		}
	})
	t.Run("hosted answer never asks chain", func(t *testing.T) {
		got, err := resolveByDiscovery(config.UpgradeDiscoveryHostedThenChain, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) { return hosted, nil },
			chain:  func() (autoLatestRelease, error) { t.Fatal("chain called"); return autoLatestRelease{}, nil },
		})
		if err != nil || got.Source != "hosted" {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	t.Run("hosted already up to date never asks chain", func(t *testing.T) {
		current := hosted
		current.Target.tag = "v3.8.0"
		got, err := resolveByDiscovery(config.UpgradeDiscoveryHostedThenChain, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) { return current, nil },
			chain:  func() (autoLatestRelease, error) { t.Fatal("chain called"); return autoLatestRelease{}, nil },
		})
		if err != nil || got.Target.tag != current.Target.tag || got.Source != "hosted" {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	t.Run("chain only never asks hosted", func(t *testing.T) {
		got, err := resolveByDiscovery(config.UpgradeDiscoveryChain, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) { t.Fatal("hosted called"); return autoLatestRelease{}, nil },
			chain:  func() (autoLatestRelease, error) { return chain, nil },
		})
		if err != nil || got.Source != "chain" {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	t.Run("hosted mode preserves failure", func(t *testing.T) {
		want := errors.New("hosted failed")
		_, err := resolveByDiscovery(config.UpgradeDiscoveryHosted, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) { return autoLatestRelease{}, want },
			chain:  func() (autoLatestRelease, error) { t.Fatal("chain called"); return chain, nil },
		})
		if !errors.Is(err, want) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestRootDiscoveryConfigBoundary(t *testing.T) {
	t.Run("malformed daemon config uses fixed default status", func(t *testing.T) {
		rawValue := "raw-daemon-value-must-not-escape"
		var cfg *config.Config
		status := ""
		for name, contents := range map[string]string{
			"syntax":  "[upgrade]\ndiscovery = \"" + rawValue + "\n",
			"mode":    "[upgrade]\ndiscovery = \"" + rawValue + "\"\n",
			"address": "[upgrade]\ndiscovery_address = \"" + rawValue + "\"\n",
		} {
			t.Run(name, func(t *testing.T) {
				target, scope := rootConfigFixture(t, contents)
				var err error
				cfg, status, err = loadRootUpgradeConfiguration(target, scope)
				if err != nil || status != upgradeDiscoveryConfigInvalidDefaulted || strings.Contains(status, rawValue) {
					t.Fatalf("status=%q err=%v", status, err)
				}
				if cfg.Upgrade.Discovery != config.UpgradeDiscoveryHostedThenChain || cfg.Upgrade.DiscoveryAddress != config.DefaultReleaseDiscoveryAddress {
					t.Fatalf("fallback upgrade config=%+v", cfg.Upgrade)
				}
			})
		}

		chainCalls := 0
		answer, err := resolveByDiscovery(cfg.Upgrade.Discovery, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) {
				return autoLatestRelease{Target: releaseTarget{tag: "v3.8.0"}, Source: "hosted", DiscoveryConfigStatus: status}, nil
			},
			chain: func() (autoLatestRelease, error) {
				chainCalls++
				return autoLatestRelease{}, errors.New("chain must not be called for a current hosted answer")
			},
		})
		if err != nil || chainCalls != 0 || answer.DiscoveryConfigStatus != upgradeDiscoveryConfigInvalidDefaulted {
			t.Fatalf("answer=%+v chainCalls=%d err=%v", answer, chainCalls, err)
		}

		deps, release, _ := automaticTestDeps(t)
		release.Target.tag = "v" + deps.current
		release.DiscoveryConfigStatus = status
		result := runAutomaticUpdate(0, deps)
		state, stateErr := readAutoUpdateState(deps.paths.statePath)
		if stateErr != nil || result.Result != "up_to_date" || result.DiscoveryConfigStatus != upgradeDiscoveryConfigInvalidDefaulted || state.LastRun == nil || state.LastRun.DiscoveryConfigStatus != upgradeDiscoveryConfigInvalidDefaulted || strings.Contains(result.Message, rawValue) {
			t.Fatalf("result=%+v state=%+v stateErr=%v", result, state, stateErr)
		}
	})

	t.Run("mode and address select a source but cannot trust its signer", func(t *testing.T) {
		fixture := newPublishFixture(t, 2_000_000)
		if err := runReleasePublish(t.Context(), fixture.opts, io.Discard, fixture.deps); err != nil {
			t.Fatal(err)
		}
		key := deriveJournalMACKey(fixture.fundingKey)
		defer wipeJournalBytes(key)
		journal, err := loadJournal(filepath.Join(fixture.opts.work, "publish-journal.json"), key)
		if err != nil {
			t.Fatal(err)
		}

		chosenAddress := "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
		contents := "[upgrade]\ndiscovery = \"chain\"\ndiscovery_address = \"" + chosenAddress + "\"\n"
		target, scope := rootConfigFixture(t, contents)
		cfg, status, err := loadRootUpgradeConfiguration(target, scope)
		if err != nil || status != upgradeDiscoveryConfigValid {
			t.Fatalf("data_dir=%q target=%q status=%q warnings=%v err=%v", cfg.Node.DataDir, target.DataDir, status, cfg.Warnings, err)
		}

		hostedCalls, chainCalls := 0, 0
		askedAddress := ""
		var report releasechain.DiscoveryResult
		_, err = resolveByDiscovery(cfg.Upgrade.Discovery, latestDiscoveryDeps{
			hosted: func() (autoLatestRelease, error) {
				hostedCalls++
				return autoLatestRelease{}, errors.New("hosted called")
			},
			chain: func() (autoLatestRelease, error) {
				chainCalls++
				askedAddress = cfg.Upgrade.DiscoveryAddress
				var discoverErr error
				report, discoverErr = releasechain.DiscoverRelease(t.Context(), askedAddress, "v3.6.0", singleHistory{journal.ManifestTxid}, fixture.source, anvilrelease.Verify)
				if discoverErr != nil {
					return autoLatestRelease{}, discoverErr
				}
				return autoLatestRelease{Source: "chain", Discovery: report}, errChainDiscoveryEmpty
			},
		})
		if !errors.Is(err, errChainDiscoveryEmpty) || hostedCalls != 0 || chainCalls != 1 || askedAddress != chosenAddress || report.SkipCounts[releasechain.SkipBadSignature] != 1 {
			t.Fatalf("hosted=%d chain=%d address=%q report=%+v err=%v", hostedCalls, chainCalls, askedAddress, report, err)
		}

		installed := false
		_, _, verifyErr := fetchVerifiedManifest(t.Context(), journal.ManifestTxid, chainVerifyDeps{fetcher: fixture.source, verify: anvilrelease.Verify})
		if verifyErr == nil {
			installed = true
		}
		if installed || verifyErr == nil {
			t.Fatalf("wrong-key manifest reached installation: installed=%t err=%v", installed, verifyErr)
		}
	})
}

func TestNodeConfigPathComesFromRecognizedExecStart(t *testing.T) {
	commands := []execCommand{{path: "/opt/anvil/anvil", argv: "/opt/anvil/anvil -config /etc/anvil/node-a.toml"}}
	if got, ok := nodeConfigPath(commands); !ok || got != "/etc/anvil/node-a.toml" {
		t.Fatalf("path=%q ok=%t", got, ok)
	}
	for _, command := range []execCommand{
		{path: "/opt/anvil/anvil", argv: "/opt/anvil/anvil"},
		{path: "/opt/anvil/anvil", argv: "/opt/anvil/anvil -config relative.toml"},
		{path: "/opt/anvil/anvil", argv: "/opt/anvil/anvil -config /a -config /b"},
	} {
		if _, ok := nodeConfigPath([]execCommand{command}); ok {
			t.Fatalf("accepted config arguments %q", command.argv)
		}
	}
}

func TestAutomaticUpdateRefusesUnitWithoutExplicitConfig(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	dataDir := filepath.Join(deps.scope.Path, "data")
	unitPath := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	unit := strings.Replace(string(raw), " -config "+filepath.Join(deps.scope.Path, "node-a.toml"), "", 1) + "WorkingDirectory=/opt/anvil\n"
	if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "settings.toml"), []byte("[upgrade]\ndiscovery = \"chain\"\n"), 0640); err != nil {
		t.Fatal(err)
	}
	target := autoServiceTarget{DataDir: dataDir, UID: os.Geteuid(), GID: os.Getegid()}
	writeTargetDesired(t, target, updatepolicy.Desired{Enabled: true, Generation: 1, UpdatedAt: now.Unix()})
	deps.resolveConfig = func(autoServiceTarget) (autoLatestRelease, error) {
		t.Fatal("unit without -config reached discovery configuration loading")
		return autoLatestRelease{}, nil
	}

	judgments, err := judgeNodeUnits(deps)
	if err != nil || len(judgments) != 1 || judgments[0].Reason != nodeReasonUnitFileValues {
		t.Fatalf("judgments=%+v err=%v", judgments, err)
	}
	if !updatepolicy.IsUnitRecognitionReason(judgments[0].Reason) || strings.Contains(nodeReasonMessage(judgments[0].Reason), "/opt/anvil") {
		t.Fatalf("unsafe refusal reason=%q message=%q", judgments[0].Reason, nodeReasonMessage(judgments[0].Reason))
	}
	if result := automaticPolicyRun(nil, deps); result.Result != updatepolicy.ReasonUnitUnrecognized || result.DiscoveryConfigStatus != "" {
		t.Fatalf("result=%+v", result)
	}
}
