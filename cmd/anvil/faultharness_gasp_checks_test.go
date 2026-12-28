package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// A GASP round can finish after rejecting an item. Keep every error reported
// at that boundary so a later storage/finalize error cannot hide behind a
// scripted refusal or the first rule observation.
type faultGASPLog struct {
	slog.Handler
	mu     sync.Mutex
	errors []error
}

func (l *faultGASPLog) Handle(ctx context.Context, rec slog.Record) error {
	return faultGASPLogHandler{l.Handler, l}.Handle(ctx, rec)
}

func (l *faultGASPLog) WithAttrs(attrs []slog.Attr) slog.Handler {
	return faultGASPLogHandler{l.Handler.WithAttrs(attrs), l}
}

func (l *faultGASPLog) WithGroup(name string) slog.Handler {
	return faultGASPLogHandler{l.Handler.WithGroup(name), l}
}

type faultGASPLogHandler struct {
	slog.Handler
	collector *faultGASPLog
}

func (h faultGASPLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return faultGASPLogHandler{h.Handler.WithAttrs(attrs), h.collector}
}

func (h faultGASPLogHandler) WithGroup(name string) slog.Handler {
	return faultGASPLogHandler{h.Handler.WithGroup(name), h.collector}
}

func (h faultGASPLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	rec.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "first_error", "error":
			if err, ok := attr.Value.Any().(error); ok {
				h.collector.mu.Lock()
				h.collector.errors = append(h.collector.errors, err)
				h.collector.mu.Unlock()
			}
		}
		return true
	})
	return h.Handler.Handle(ctx, rec)
}

func (l *faultGASPLog) check(t *testing.T, accepted func(error) bool, returned error) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, err := range append(l.errors, returned) {
		if err != nil {
			require.True(t, accepted != nil && accepted(err), "unexpected GASP error: %v", err)
		}
	}
	l.errors = nil
}

func TestFaultHarnessContextualGASPLog(t *testing.T) {
	var output faultLogBuffer
	h := &faultGASPLog{Handler: slog.NewTextHandler(&output, nil)}
	withTopic := slog.New(h).With("topic", "tm_neutral")
	attrError := errors.New("attribute fixture error")
	groupError := errors.New("group fixture error")
	withTopic.Error("fixture", "error", attrError)
	withTopic.WithGroup("round").Error("fixture", "first_error", groupError)

	var collected []error
	h.check(t, func(err error) bool {
		collected = append(collected, err)
		return true
	}, nil)
	require.Equal(t, []error{attrError, groupError}, collected)
	require.Contains(t, output.String(), "topic=tm_neutral")
	require.Contains(t, output.String(), "round.first_error=")
}

type faultGASPPeerClient struct {
	*http.Client
	mu       sync.Mutex
	failures []error
}

const faultScriptedRefusalHeader = "X-Fault-Fixture-Refusal"

func (c *faultGASPPeerClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.Client.Do(req)
	failure := err
	if err == nil && resp.StatusCode != http.StatusOK &&
		!(resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(faultScriptedRefusalHeader) == "hold") {
		failure = fmt.Errorf("%s got unexpected fixture HTTP %d", req.URL.Path, resp.StatusCode)
	}
	if failure != nil {
		c.mu.Lock()
		c.failures = append(c.failures, failure)
		c.mu.Unlock()
	}
	return resp, err
}

func (c *faultGASPPeerClient) check(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Empty(t, c.failures, "fixture peer transport failures")
}
