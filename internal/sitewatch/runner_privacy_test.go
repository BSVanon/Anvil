package sitewatch

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/testlog"
)

func TestWatchRunnerPrivateLogs(t *testing.T) {
	f := newRunnerFixture(t, false)
	const address = "192.0.2.177"
	const privatePath = "private-canary-path"
	f.writer.step = fsutil.WriteFileSync
	capture := testlog.Start(t)
	f.runner.cfg.Logger = slog.Default()
	f.run()
	f.set(2, 1)
	f.run()
	f.runner.cfg.Resolve = func(context.Context, string, int) (content.VersionLocation, error) {
		return content.VersionLocation{}, errors.New(address + "/" + privatePath)
	}
	f.run()
	output := capture.Finish()
	logs := output.Stdout + output.Stderr + output.Log
	if !strings.Contains(logs, "sitewatch state_unwritten") {
		t.Fatal("capture did not exercise the failed write")
	}
	for _, private := range []string{siteA, address, privatePath, point(1), point(2), point(100)} {
		if strings.Contains(logs, private) {
			t.Fatal("watched-site data escaped in a log")
		}
	}
}
