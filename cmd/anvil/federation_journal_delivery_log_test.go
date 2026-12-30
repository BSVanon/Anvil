package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
)

func TestJournalTrackerGiveUpLogsSevenDayWarning(t *testing.T) {
	const tracker = "https://tracker.invalid"
	eng, actions, _ := journalMintForBackoffTest(t, tracker)
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("tracker unavailable")
	}))
	entry := automaticTestEntries(t, actions)[0]
	actions.now = func() time.Time { return entry.FirstSeen.Add(publication.Expiry + time.Second) }
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if err := actions.retryDelivery(t.Context(), eng, nil, logger); err != nil {
		t.Fatal(err)
	}
	if entries := automaticTestEntries(t, actions); len(entries) != 1 || len(entries[0].Trackers) != 0 {
		t.Fatal("expired tracker is still queued")
	}
	const warning = `level=WARN msg="publication delivery expired after seven days"`
	if got := logs.String(); strings.Count(got, warning) != 1 || !strings.Contains(got, warning+" topics=1\n") {
		t.Fatalf("expected one delivery give-up warning for one topic: %q", got)
	}
}
