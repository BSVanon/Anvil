package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
)

type latestReleaseMetadata struct {
	TagName     *string `json:"tag_name"`
	PublishedAt *string `json:"published_at"`
	Prerelease  *bool   `json:"prerelease"`
	Draft       *bool   `json:"draft"`
	ServerDate  time.Time
}

func fetchLatestReleaseMetadata(client *http.Client, apiURL string) (latestReleaseMetadata, error) {
	body, headers, err := downloadBytesAndHeaders(client, apiURL, "GitHub API response", githubAPIMaxBytes, metadataRequestLimit)
	if err != nil {
		return latestReleaseMetadata{}, fmt.Errorf("GitHub API request failed: %w", err)
	}
	var metadata latestReleaseMetadata
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&metadata); err != nil {
		return latestReleaseMetadata{}, fmt.Errorf("parse GitHub response: %w", err)
	}
	if err := ensureJSONEnd(decoder); err != nil {
		return latestReleaseMetadata{}, fmt.Errorf("parse GitHub response: %w", err)
	}
	if date := headers.Get("Date"); date != "" {
		metadata.ServerDate, err = http.ParseTime(date)
		if err != nil {
			return latestReleaseMetadata{}, fmt.Errorf("parse GitHub Date header: %w", err)
		}
	}
	return metadata, nil
}

func ensureJSONEnd(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		return err
	}
	return errors.New("response contains more than one JSON value")
}

func requireLatestTag(metadata latestReleaseMetadata) (string, error) {
	if metadata.TagName == nil || *metadata.TagName == "" {
		return "", errors.New("GitHub response is missing tag_name")
	}
	if err := anvilrelease.ValidTag(*metadata.TagName); err != nil {
		return "", fmt.Errorf("invalid GitHub release tag %s: %w", quotedUntrustedTag(*metadata.TagName), err)
	}
	return *metadata.TagName, nil
}

func requireAutomaticMetadata(metadata latestReleaseMetadata) (string, error) {
	tag, err := requireLatestTag(metadata)
	if err != nil {
		return tag, err
	}
	if metadata.PublishedAt == nil {
		return tag, errors.New("GitHub response is missing published_at")
	}
	if metadata.Prerelease == nil {
		return tag, errors.New("GitHub response is missing prerelease")
	}
	if metadata.Draft == nil {
		return tag, errors.New("GitHub response is missing draft")
	}
	if metadata.ServerDate.IsZero() {
		return tag, errors.New("GitHub response is missing Date header")
	}
	return tag, nil
}

func releaseTargetForTag(tag, binary, downloadBase string) releaseTarget {
	base := strings.TrimRight(downloadBase, "/") + "/" + tag + "/"
	return releaseTarget{
		tag:          tag,
		binaryName:   binary,
		binaryURL:    base + binary,
		checksumsURL: base + "checksums.txt",
		signatureURL: base + "checksums.txt.sig",
	}
}
