package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func bothSourcesFail() (autoLatestRelease, error, error, latestDiscoveryDeps) {
	hostedErr := &httpStatusError{status: http.StatusTooManyRequests, url: "https://example.invalid/private-discovery"}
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
	for _, want := range []string{"hosted: server returned 429 for https://example.invalid/private-discovery", "chain: chain discovery found no valid signed release"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	if !errors.Is(err, hostedErr) || !errors.Is(err, chainErr) {
		t.Fatalf("error %q hides one source's error from errors.Is", err)
	}
}

// The automatic-upgrade status names both sources and publishes fixed reasons.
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
	for _, want := range []string{"hosted: discovery rate limit exceeded (error_class=other)", "chain: chain discovery found no valid signed release (error_class=other)"} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("status message %q does not contain %q", got.Message, want)
		}
	}
	if strings.Contains(got.Message, "https://example.invalid/private-discovery") {
		t.Fatalf("status message %q contains raw release source text", got.Message)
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

func TestAutomaticSingleSourceDiscoveryReasons(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{config.UpgradeDiscoveryHosted, "hosted: discovery rate limit exceeded"},
		{config.UpgradeDiscoveryChain, "chain: chain discovery found no valid signed release"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			_, _, _, deps := bothSourcesFail()
			deps.automatic = true
			_, err := resolveByDiscovery(tc.mode, deps)
			got := automaticDiscoveryDiagnostic(err)
			if !strings.Contains(got, tc.want+" (error_class=other)") || strings.Contains(got, "example.invalid") {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}
