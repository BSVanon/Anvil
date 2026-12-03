package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func bothSourcesFail() (autoLatestRelease, error, error, latestDiscoveryDeps) {
	hostedErr := errors.New("github API rate limit exceeded")
	return autoLatestRelease{}, hostedErr, errChainDiscoveryEmpty, latestDiscoveryDeps{
		hosted: func() (autoLatestRelease, error) { return autoLatestRelease{}, hostedErr },
		chain:  func() (autoLatestRelease, error) { return autoLatestRelease{}, errChainDiscoveryEmpty },
	}
}

// When every source fails, the error names each source and why, not only the
// last one tried.
func TestUpgradeDiscoveryNamesEverySourceWhenAllFail(t *testing.T) {
	_, hostedErr, chainErr, deps := bothSourcesFail()
	_, err := resolveByDiscovery(config.UpgradeDiscoveryHostedThenChain, deps)
	if err == nil {
		t.Fatal("both sources failed but no error was returned")
	}
	for _, want := range []string{"hosted: github API rate limit exceeded", "chain: chain discovery found no valid signed release"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if !errors.Is(err, hostedErr) || !errors.Is(err, chainErr) {
		t.Fatalf("error %q hides one source's error from errors.Is", err)
	}
}

// The automatic-upgrade status carries the same per-source reasons.
func TestAutomaticStatusNamesEverySourceWhenAllFail(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	_, _, _, discovery := bothSourcesFail()
	deps.resolve = func() (autoLatestRelease, error) {
		return resolveByDiscovery(config.UpgradeDiscoveryHostedThenChain, discovery)
	}
	got := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if got.Result != "failed" {
		t.Fatalf("result = %s, want failed (%s)", got.Result, got.Message)
	}
	for _, want := range []string{"hosted: github API rate limit exceeded", "chain: chain discovery found no valid signed release"} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("status message %q does not contain %q", got.Message, want)
		}
	}
}

// One source failing and the other answering is not an error.
func TestUpgradeDiscoveryOneSourceFailingIsNotAnError(t *testing.T) {
	_, _, _, deps := bothSourcesFail()
	deps.chain = func() (autoLatestRelease, error) { return autoLatestRelease{Source: "chain"}, nil }
	got, err := resolveByDiscovery(config.UpgradeDiscoveryHostedThenChain, deps)
	if err != nil || got.Source != "chain" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}
