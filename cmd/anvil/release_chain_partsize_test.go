package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/releasechain"
)

func TestPublishPartSizeParsingAndBounds(t *testing.T) {
	base := []string{"--tag", "v3.7.0", "--funding-key", "key"}
	for _, test := range []struct {
		name  string
		value string
		want  int
		ok    bool
	}{
		{"minimum", "1000", 1000, true},
		{"maximum", "400000", releasechain.MaxPartData, true},
		{"too-small", "999", 0, false},
		{"too-large", "400001", 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts, err := parsePublishOptions(append(append([]string(nil), base...), "--part-size", test.value))
			if test.ok && (err != nil || opts.partSize != test.want || !opts.partSizeSet) {
				t.Fatalf("opts=%+v error=%v", opts, err)
			}
			if !test.ok && err == nil {
				t.Fatalf("accepted part size %s", test.value)
			}
		})
	}
	opts, err := parsePublishOptions(base)
	if err != nil || opts.partSize != defaultPublishPartSize || opts.partSizeSet {
		t.Fatalf("default opts=%+v error=%v", opts, err)
	}
}

func TestPublishPlanPrintsPartSize(t *testing.T) {
	f := newPublishFixture(t, 2_000_000)
	f.opts.fundingTxid = ""
	var out bytes.Buffer
	if err := runReleasePublish(t.Context(), f.opts, &out, f.deps); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "part size: 64 bytes") || !strings.Contains(out.String(), "--part-size 64") {
		t.Fatalf("plan output does not preserve part size: %q", out.String())
	}
}

func TestPrepareBinaryReportsMinimumPartSize(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 1100_000)
	var seed uint32 = 19
	for i := range data {
		seed = seed*1664525 + 1013904223
		data[i] = byte(seed >> 24)
	}
	path := filepath.Join(dir, "anvil-linux-amd64")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	_, err := releasechain.PrepareBinary(path, filepath.Join(dir, "work"), "anvil-linux-amd64", hex.EncodeToString(digest[:]), 1000)
	if err == nil || !strings.Contains(err.Error(), "smallest size that fits") {
		t.Fatalf("error=%v", err)
	}
	compressed, statErr := os.Stat(filepath.Join(dir, "work", "anvil-linux-amd64.zst"))
	if statErr != nil {
		t.Fatal(statErr)
	}
	minimum := (compressed.Size() + releasechain.MaxPartsPerBinary - 1) / releasechain.MaxPartsPerBinary
	if !strings.Contains(err.Error(), strconv.FormatInt(minimum, 10)) {
		t.Fatalf("error %q does not name minimum %d", err, minimum)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "work", "publish-journal.json")); !os.IsNotExist(statErr) {
		t.Fatalf("journal exists after part-count refusal: %v", statErr)
	}
}

func TestPublishPartSizeResumeConflict(t *testing.T) {
	f, _, _, key := pendingJournalFixture(t)
	defer wipeJournalBytes(key)
	f.opts.partSize = 2000
	f.opts.partSizeSet = true
	err := assertPublishRefusedBeforePrompt(t, f)
	if !strings.Contains(err.Error(), "flags conflict") {
		t.Fatalf("error=%v", err)
	}
}
