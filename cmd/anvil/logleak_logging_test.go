package main

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/enginelog"
)

func TestLogLeakDefaultLoggingUnchanged(t *testing.T) {
	oldLogger, oldRepeats := slog.Default(), engineRepeats
	oldWriter, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(oldLogger)
		engineRepeats = oldRepeats
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	})
	log.SetPrefix("")
	var before, after bytes.Buffer
	old := slog.New(goodneighbour.NewRepeatHandler(enginelog.Wrap(slog.NewTextHandler(&before, nil)), 2).
		WithRecordLevel(enginelog.OutsideHostLevel))
	log.SetOutput(&after)
	current, _ := installEngineLog(2)
	for _, logger := range []*slog.Logger{old, current} {
		logger.Debug("default debug probe")
		logger.Info("default info probe", "n", 1)
		logger.Info("default info probe", "n", 2)
		logger.Error("default error probe")
	}
	stripTime := func(s string) string {
		var lines []string
		for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
			_, rest, _ := strings.Cut(line, " ")
			lines = append(lines, rest)
		}
		return strings.Join(lines, "\n")
	}
	if got, want := stripTime(after.String()), stripTime(before.String()); got != want || !strings.Contains(want, "level=INFO") {
		t.Fatalf("new output %q, old output %q", got, want)
	}
	log.Print("standard logging probe")
	if !strings.Contains(after.String(), "standard logging probe") {
		t.Fatal("package log did not reach the installed logger")
	}
}
