package goodneighbour

import (
	"bytes"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

func TestHTTPPanicReportsRepeatAsUnits(t *testing.T) {
	var out bytes.Buffer
	repeats := NewRepeatHandler(slog.NewTextHandler(&out, nil), 1)
	now := time.Now().Truncate(time.Minute).Add(time.Second)
	repeats.now = func() time.Time { return now }
	oldWriter, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(NewStandardLogWriter(slog.New(repeats)))
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
		repeats.state.mu.Lock()
		defer repeats.state.mu.Unlock()
		if repeats.state.timer != nil {
			repeats.state.timer.Stop()
		}
	})

	const secret = "client_private_panic_value"
	mux := http.NewServeMux()
	mux.HandleFunc("/first", func(http.ResponseWriter, *http.Request) { panic(secret) })
	mux.HandleFunc("/second", func(http.ResponseWriter, *http.Request) { panic(secret) })
	server := httptest.NewUnstartedServer(mux)
	records := make(panicReportCapture, 3)
	server.Config.ErrorLog = log.New(records, "", 0)
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second

	var stacks []string
	for _, path := range []string{"/first", "/second", "/first"} {
		res, err := client.Get(server.URL + path)
		if res != nil {
			res.Body.Close()
		}
		if err == nil {
			t.Fatalf("%s did not panic", path)
		}
		select {
		case report := <-records:
			_, stack, ok := strings.Cut(report, "\n")
			if !ok || !strings.HasPrefix(stack, "goroutine ") {
				t.Fatalf("missing runtime stack in %q", report)
			}
			stacks = append(stacks, stack)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for the error log for %s", path)
		}
	}
	repeats.FlushSummaries(t.Context())
	got := out.String()
	if strings.Count(got, "http: panic serving: value withheld") != 2 ||
		strings.Count(got, "suppressed 1 similar lines") != 1 ||
		strings.Contains(got, secret) {
		t.Errorf("expected two reports and a summary of one duplicate, got %s", got)
	}
	// The logged frames are the runtime's frames with their argument words
	// withheld (they can carry request values), as logaddr.PanicStack writes them.
	if strings.Contains(got, "ServeHTTP(0x") || strings.Contains(got, "panic({0x") {
		t.Errorf("frame argument words reached the output: %s", got)
	}
	for _, stack := range stacks[:2] {
		if !strings.Contains(got, "stack="+strconv.Quote(strings.TrimRight(logaddr.PanicStack(stack), "\n"))) {
			t.Errorf("report lost frames from %q", stack)
		}
	}
	if strings.Contains(got, "stack="+strconv.Quote(strings.TrimRight(logaddr.PanicStack(stacks[2]), "\n"))) {
		t.Error("duplicate report reached the output")
	}
}

type panicReportCapture chan string

func (c panicReportCapture) Write(p []byte) (int, error) {
	n, err := logaddr.ErrorLog().Writer().Write(p)
	c <- string(p)
	return n, err
}

func TestHTTPPanicReportsKeepFramesWhenRepeatTableIsFull(t *testing.T) {
	var out bytes.Buffer
	repeats := NewRepeatHandler(slog.NewTextHandler(&out, nil), 1)
	repeats.now = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	logger := slog.New(repeats)
	for i := range maxTemplates {
		logger.Info(distinctTemplate(i))
	}
	out.Reset()
	for _, frames := range []string{"goroutine 7 [running]:\nfirst()\n\tfirst.go:10", "goroutine 8 [running]:\nsecond()\n\tsecond.go:12"} {
		logger.Info("http: panic serving: value withheld", "stack", frames)
		if !strings.Contains(out.String(), "stack="+strconv.Quote(frames)) {
			t.Fatalf("full table dropped report %q", frames)
		}
	}
	if got := len(repeats.state.lines); got != maxTemplates {
		t.Fatalf("repeat table grew to %d keys", got)
	}
}
