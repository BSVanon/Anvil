package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

func TestStartupWarningReason(t *testing.T) {
	const private = "/private/marker"
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, nil))
	warnStartupError(logger, "startup warning", fmt.Errorf("%s: %w", private, chainnet.ErrDataDirMarker))
	line := output.String()
	if !strings.Contains(line, "level=WARN") || !strings.Contains(line, "error_class=other reason="+strconv.Quote(chainnet.ErrDataDirMarker.Error())) ||
		strings.Contains(line, private) {
		t.Errorf("unexpected fixed-reason warning: %s", line)
	}

	output.Reset()
	warnStartupError(logger, "startup warning", errors.New(private))
	line = output.String()
	if !strings.Contains(line, "error_class=other") || strings.Contains(line, "reason=") || strings.Contains(line, private) {
		t.Errorf("unexpected class-only warning: %s", line)
	}
}
