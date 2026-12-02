package releasechain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const (
	DiscoveryMaxHistoryEntries = 8_000
	DiscoveryMaxPages          = 10
	DiscoveryMaxCandidates     = 256
	DiscoveryMaxCandidateBytes = 128 << 10
	DiscoveryHistoryPageSize   = 1000
)

const (
	DiscoveryStatusSelected = "selected"
	DiscoveryStatusNoUpdate = "no_update"
	DiscoveryStatusNotFound = "none_found"
	DiscoveryStatusConflict = "conflict"

	SkipInvalidHistory = "invalid_history"
	SkipFetchFailed    = "fetch_failed"
	SkipOversize       = "oversize"
	SkipNotManifest    = "not_manifest"
	SkipBadSignature   = "bad_signature"
	SkipUnstable       = "unstable"
	SkipReplay         = "replay"
	SkipConflict       = "conflict"
	SkipCandidateBound = "candidate_bound"

	DiscoveryPageBound      = "page_bound"
	DiscoveryEntryBound     = "entry_bound"
	DiscoveryCandidateBound = SkipCandidateBound
	DiscoveryCursorCycle    = "cursor_cycle"
)

type DiscoveryVerifier func(string, []byte, []byte) (*ec.PublicKey, error)

type boundedDiscoveryFetcher interface {
	FetchRawTxBounded(context.Context, string, int64) ([]byte, string, error)
}

type DiscoveryResult struct {
	Source           string         `json:"source"`
	Status           string         `json:"status"`
	ManifestTxid     string         `json:"manifest_txid,omitempty"`
	Version          string         `json:"version,omitempty"`
	ManifestHeight   uint64         `json:"manifest_height,omitempty"`
	OldestHeight     uint64         `json:"oldest_height,omitempty"`
	EntryCount       int            `json:"entry_count"`
	IndexerTip       uint64         `json:"indexer_tip,omitempty"`
	Incomplete       bool           `json:"incomplete"`
	IncompleteBound  string         `json:"incomplete_bound,omitempty"`
	SkipCounts       map[string]int `json:"skip_counts"`
	ConflictVersions []string       `json:"conflict_versions,omitempty"`
	ServerDate       time.Time      `json:"-"`
}

type discoveredManifest struct {
	txid, tag, fingerprint string
	height                 uint64
}

// DiscoverRelease performs one stateless, confirmed-only scan. Provider
// cursors and all candidate state die with this call.
func DiscoverRelease(ctx context.Context, address, current string, history txsource.AddressHistoryProvider, fetcher Fetcher, verify DiscoveryVerifier) (DiscoveryResult, error) {
	result := DiscoveryResult{Source: "chain", Status: DiscoveryStatusNotFound, SkipCounts: make(map[string]int)}
	if history == nil || fetcher == nil || verify == nil {
		return result, errors.New("release discovery dependencies are incomplete")
	}
	if _, err := canonicalVersion(current); err != nil {
		return result, errors.New("running version is not a stable semantic version")
	}
	versions := make(map[string]map[string]discoveredManifest)
	cursor := ""
	seenCursors := make(map[string]bool)
	candidates := 0
	for pageNumber := 0; ; pageNumber++ {
		if pageNumber >= DiscoveryMaxPages {
			result.Incomplete = true
			result.IncompleteBound = DiscoveryPageBound
			break
		}
		remaining := DiscoveryMaxHistoryEntries - result.EntryCount
		if remaining <= 0 {
			result.Incomplete = true
			result.IncompleteBound = DiscoveryEntryBound
			break
		}
		limit := DiscoveryHistoryPageSize
		if remaining < limit {
			limit = remaining
		}
		page, err := history.ConfirmedHistory(ctx, address, cursor, limit)
		if err != nil {
			return result, err
		}
		if pageNumber == 0 {
			result.IndexerTip = page.Tip
			result.ServerDate = page.ServerDate
		}
		for index, entry := range page.Entries {
			if result.EntryCount >= DiscoveryMaxHistoryEntries {
				result.Incomplete = true
				result.IncompleteBound = DiscoveryEntryBound
				break
			}
			result.EntryCount++
			if result.OldestHeight == 0 || (entry.Height != 0 && entry.Height < result.OldestHeight) {
				result.OldestHeight = entry.Height
			}
			if !txsource.ValidTxid(entry.Txid) || entry.Height == 0 {
				result.SkipCounts[SkipInvalidHistory]++
				continue
			}
			if candidates >= DiscoveryMaxCandidates {
				result.SkipCounts[SkipCandidateBound]++
				result.Incomplete = true
				result.IncompleteBound = DiscoveryCandidateBound
				_ = index
				break
			}
			candidates++
			var raw []byte
			var fetchErr error
			if bounded, ok := fetcher.(boundedDiscoveryFetcher); ok {
				raw, _, fetchErr = bounded.FetchRawTxBounded(ctx, entry.Txid, DiscoveryMaxCandidateBytes)
			} else {
				raw, _, fetchErr = fetcher.FetchRawTx(ctx, entry.Txid)
			}
			if fetchErr != nil {
				if errors.Is(fetchErr, txsource.ErrResponseTooLarge) {
					result.SkipCounts[SkipOversize]++
				} else {
					result.SkipCounts[SkipFetchFailed]++
				}
				continue
			}
			if len(raw) > DiscoveryMaxCandidateBytes {
				result.SkipCounts[SkipOversize]++
				continue
			}
			manifest, exact, parseErr := ParseManifestTransaction(raw, entry.Txid)
			if parseErr != nil {
				if unstableManifestCandidate(raw, entry.Txid) {
					result.SkipCounts[SkipUnstable]++
				} else {
					result.SkipCounts[SkipNotManifest]++
				}
				continue
			}
			if strings.ContainsAny(manifest.Tag, "+-") {
				result.SkipCounts[SkipUnstable]++
				continue
			}
			signature, sigErr := anvilrelease.ParseSigFile(manifest.Signature)
			if sigErr != nil {
				result.SkipCounts[SkipBadSignature]++
				continue
			}
			if _, verifyErr := verify(manifest.Tag, manifest.Checksums, signature); verifyErr != nil {
				result.SkipCounts[SkipBadSignature]++
				continue
			}
			digest := sha256.Sum256(exact)
			fingerprint := hex.EncodeToString(digest[:])
			byContent := versions[manifest.Tag]
			if byContent == nil {
				byContent = make(map[string]discoveredManifest)
				versions[manifest.Tag] = byContent
			}
			if _, replay := byContent[fingerprint]; replay {
				result.SkipCounts[SkipReplay]++
				continue
			}
			if len(byContent) != 0 {
				result.SkipCounts[SkipConflict]++
			}
			byContent[fingerprint] = discoveredManifest{entry.Txid, manifest.Tag, fingerprint, entry.Height}
		}
		if result.Incomplete {
			break
		}
		if page.NextCursor == "" {
			break
		}
		if page.NextCursor == cursor || seenCursors[page.NextCursor] {
			result.Incomplete = true
			result.IncompleteBound = DiscoveryCursorCycle
			break
		}
		seenCursors[page.NextCursor] = true
		cursor = page.NextCursor
	}

	var highest string
	for version, contents := range versions {
		if len(contents) > 1 {
			result.ConflictVersions = append(result.ConflictVersions, version)
		}
		if highest == "" || compareCanonicalVersions(version, highest) > 0 {
			highest = version
		}
	}
	sort.Slice(result.ConflictVersions, func(i, j int) bool {
		return compareCanonicalVersions(result.ConflictVersions[i], result.ConflictVersions[j]) > 0
	})
	if highest == "" {
		return result, nil
	}
	contents := versions[highest]
	result.Version = highest
	if len(contents) > 1 {
		result.Status = DiscoveryStatusConflict
		return result, nil
	}
	for _, candidate := range contents {
		result.ManifestTxid, result.ManifestHeight = candidate.txid, candidate.height
	}
	if compareCanonicalVersions(highest, current) <= 0 {
		result.Status = DiscoveryStatusNoUpdate
		return result, nil
	}
	result.Status = DiscoveryStatusSelected
	return result, nil
}

func unstableManifestCandidate(raw []byte, txid string) bool {
	if bindRawTransaction(raw, txid) != nil {
		return false
	}
	record, err := FindSingleB(raw, ManifestMediaType, ManifestEncoding)
	if err != nil {
		return false
	}
	var header struct {
		Tag string `json:"tag"`
	}
	return json.Unmarshal(record.Data, &header) == nil && strings.HasPrefix(header.Tag, "v") && strings.ContainsAny(header.Tag, "+-")
}

func canonicalVersion(version string) ([3]uint64, error) {
	var parsed [3]uint64
	if anvilrelease.ValidTag(version) != nil {
		version = "v" + version
	}
	if err := anvilrelease.ValidTag(version); err != nil {
		return parsed, err
	}
	for index, part := range strings.Split(strings.TrimPrefix(version, "v"), ".") {
		parsed[index], _ = strconv.ParseUint(part, 10, 64)
	}
	return parsed, nil
}

func compareCanonicalVersions(a, b string) int {
	ap, _ := canonicalVersion(a)
	bp, _ := canonicalVersion(b)
	for index := range ap {
		if ap[index] < bp[index] {
			return -1
		}
		if ap[index] > bp[index] {
			return 1
		}
	}
	return 0
}
