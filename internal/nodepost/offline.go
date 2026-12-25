package nodepost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

const recoveryMarker = "nodepost-recovery"

var (
	ErrDaemonRunning = errors.New("nodepost_daemon_running")
	ErrReplacement   = errors.New("nodepost_replacement_refused")
	ErrCoinFreed     = errors.New("nodepost_coin_freed_no_replacement_saved")
	ErrClaimRestored = errors.New("nodepost_coin_freed_no_replacement_saved_original_claim_restored")
	// ErrReportedMined: a configured status source reported the original
	// mined, or a fetched path for it is not confirmed by local headers. It
	// refuses this attempt's new build and settles nothing.
	ErrReportedMined error = refusal("nodepost_replacement_refused_original_reported_mined")
	// ErrStatusUnavailable: no configured status source answered cleanly for
	// the original: none is configured, or each failed.
	ErrStatusUnavailable error = refusal("nodepost_replacement_refused_no_status_source")
	// ErrLegacyRelease: a coin_freed marker from before transactional release
	// left the original's one input released with no replacement. A rerun
	// cannot build from it; see the offline recovery docs.
	ErrLegacyRelease = errors.New("nodepost_coin_freed_legacy_release")
)

// refusal is a fixed refusal code that is also an ErrReplacement.
type refusal string

func (e refusal) Error() string        { return string(e) }
func (e refusal) Is(target error) bool { return target == ErrReplacement }

type recoveryStage string

const (
	recoveryPrepared recoveryStage = "prepared"
	recoveryFreed    recoveryStage = "coin_freed"
	recoverySigned   recoveryStage = "replacement_signed"
	recoverySaved    recoveryStage = "both_saved"
)

type recoveryProgress struct {
	Key         string        `json:"key"`
	Stage       recoveryStage `json:"stage"`
	Replacement *Candidate    `json:"replacement,omitempty"`
}

// RecoveryInterrupted reports whether the daemon must leave the wallet closed.
func RecoveryInterrupted(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, recoveryMarker))
	return !errors.Is(err, os.ErrNotExist)
}

func readRecovery(path string) (recoveryProgress, error) {
	data, err := readPrivateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return recoveryProgress{}, nil
	}
	if err != nil {
		return recoveryProgress{}, ErrOffline
	}
	// The first journal format wrote just the key as the recovery marker.
	if validKey(string(data)) {
		return recoveryProgress{Key: string(data), Stage: recoveryPrepared}, nil
	}
	var marker recoveryProgress
	if decodeStrict(data, &marker) != nil || !validKey(marker.Key) {
		return recoveryProgress{}, ErrOffline
	}
	switch marker.Stage {
	case recoveryPrepared, recoveryFreed:
		if marker.Replacement == nil {
			return marker, nil
		}
	case recoverySigned, recoverySaved:
		if marker.Replacement != nil && marker.Replacement.valid() && len(marker.Replacement.Change) != 0 {
			return marker, nil
		}
	}
	return recoveryProgress{}, ErrOffline
}

// PrepareReplacement validates the parked original and any previously signed
// candidate. The returned operation checkpoints nil after releasing the inputs
// and the signed candidate before committing the release and new claims.
type PrepareReplacement func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error)

// HoldsOriginal reports whether the wallet's parked original still claims its
// complete input set.
type HoldsOriginal func(context.Context, Candidate) bool

// ReplaceOffline is ReplaceOfflineChecked without a separate claim check.
func (p *Poster) ReplaceOffline(ctx context.Context, lock *DirLock, key string, prepare PrepareReplacement) (string, error) {
	return p.ReplaceOfflineChecked(ctx, lock, key, prepare, nil)
}

// ReplaceOfflineChecked requires the exclusive daemon lock to be held before
// opening the wallet. It resumes a durable marker for this key, if present. A
// fresh run, and every rerun without a committed replacement, first checks
// eligibility. A rerun that is no longer eligible clears its marker once holds
// confirms the original still claims every input; otherwise it only lets the
// wallet finish an already committed replacement, refusing the release
// checkpoint that a new build makes first.
func (p *Poster) ReplaceOfflineChecked(ctx context.Context, lock *DirLock, key string, prepare PrepareReplacement, holds HoldsOriginal) (string, error) {
	p.workMu.Lock()
	defer p.workMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if lock == nil || lock.file == nil || lock.dir != filepath.Clean(p.dir) {
		return "", ErrDaemonRunning
	}
	jlock, err := lockJournal(p.dir)
	if err != nil {
		return "", err
	}
	defer jlock.Close()
	markerPath := filepath.Join(p.dir, recoveryMarker)
	marker, err := readRecovery(markerPath)
	if err != nil || (marker.Key != "" && marker.Key != key) {
		return "", ErrOffline
	}
	j, err := readJournal(filepath.Join(p.dir, journalName))
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(j.Entries, func(item record) bool { return item.Key == key })
	if i < 0 || j.Entries[i].Stage != StageSigned {
		return "", ErrReplacement
	}
	item := &j.Entries[i]
	if item.Replacement != nil {
		if marker.Key == "" || (marker.Replacement != nil && !sameCandidate(*item.Replacement, *marker.Replacement)) {
			return "", ErrReplacement
		}
		// If journal rename outlived the last marker write, sync it before
		// discarding the older checkpoint.
		if err := syncDir(p.dir); err != nil {
			return "", err
		}
		return finishRecovery(markerPath, item.Replacement.TxID)
	}
	if marker.Stage == recoverySaved || (marker.Replacement != nil && !sameFunding(item.Original.Funding, marker.Replacement.Funding)) {
		return "", ErrOffline
	}
	fresh := marker.Key == ""
	// Every run without a committed replacement checks eligibility first. An
	// ineligible rerun clears its marker when the original still holds every
	// input; otherwise it may only finish a replacement the wallet committed.
	finishOnly := false
	check, held := p.needsEligibility(ctx, marker, item.Original, holds)
	if !check {
		// A false read-back may also mean the read failed: without a check,
		// only a replacement the wallet already committed may be finished.
		finishOnly = true
	}
	var refused error
	if check {
		refused = p.replacementRefusal(ctx, *item)
	}
	if refused != nil {
		if fresh {
			return "", refused
		}
		if held == nil && holds != nil {
			held = new(holds(ctx, item.Original))
		}
		if held != nil && *held {
			if _, err := finishRecovery(markerPath, ""); err != nil {
				return "", err
			}
			return "", refused
		}
		finishOnly = true
	}
	replace, err := prepare(ctx, item.Original, marker.Replacement, !fresh)
	if err != nil || replace == nil {
		if !fresh && errors.Is(err, ErrClaimRestored) {
			return completeRestoration(markerPath)
		}
		if fresh {
			return "", ErrReplacement
		}
		return "", recoveryError(marker)
	}
	if fresh {
		marker = recoveryProgress{Key: key, Stage: recoveryPrepared}
		if err := p.saveRecovery(markerPath, marker); err != nil {
			return "", err
		}
	}

	replacement, err := replace(ctx, func(c *Candidate) error {
		if c == nil && finishOnly {
			return ErrReplacement
		}
		if c == nil {
			marker.Stage, marker.Replacement = recoveryFreed, nil
		} else {
			item.Replacement = c
			if !j.valid() || !journalFits(j) {
				return ErrNotWritten
			}
			marker.Stage, marker.Replacement = recoverySigned, c
		}
		return p.saveRecovery(markerPath, marker)
	})
	if err != nil {
		if !fresh && errors.Is(err, ErrClaimRestored) {
			return completeRestoration(markerPath)
		}
		// The wallet identified a pre-transactional release that finish-only
		// cannot complete: name the state rather than the generic stall.
		if finishOnly && marker.Stage == recoveryFreed && errors.Is(err, ErrLegacyRelease) {
			return "", ErrLegacyRelease
		}
		return "", recoveryError(marker)
	}
	if marker.Replacement == nil || !sameCandidate(replacement, *marker.Replacement) {
		return "", ErrOffline
	}
	item.Replacement = &replacement
	if !j.valid() || !journalFits(j) || p.persist(j) != nil {
		return "", ErrOffline
	}
	marker.Stage = recoverySaved
	if err := p.saveRecovery(markerPath, marker); err != nil {
		return "", ErrOffline
	}
	return finishRecovery(markerPath, replacement.TxID)
}

// needsEligibility reports whether this run must pass replacementRefusal, and
// the claim read-back when it was taken. The release, the claims and the
// signed action commit in one wallet transaction after the coin_freed and
// replacement_signed checkpoints, so those markers prove nothing committed:
// only a wallet whose original no longer holds its inputs has committed a
// replacement there. A prepared marker, including a key-only one, is always
// checked; finish-only still lets a committed replacement complete.
func (p *Poster) needsEligibility(ctx context.Context, marker recoveryProgress, original Candidate, holds HoldsOriginal) (bool, *bool) {
	if marker.Key == "" || marker.Stage == recoveryPrepared || holds == nil {
		return true, nil
	}
	held := holds(ctx, original)
	return held, &held
}

// replacementRefusal returns nil when a new replacement may be built, else
// its fixed refusal code.
func (p *Poster) replacementRefusal(ctx context.Context, item record) error {
	if item.ReadbackFailed || p.readback[item.Key] == item.Original.TxID || p.deps.Headers == nil {
		return ErrReplacement
	}
	height, err := p.deps.Headers.CurrentHeight(ctx)
	if err != nil || elapsed(height, item.Started) < p.alarmBlocks {
		return ErrReplacement
	}
	if err := p.originalRefusal(ctx, item.Original.TxID); err != nil {
		return err
	}
	// Without an all-provider checker nothing proves the inputs unspent, so
	// no replacement is built, whatever the input count.
	if p.deps.Spends == nil {
		return ErrReplacement
	}
	// Every provider must answer unspent for every input. An unavailable or
	// unverifiable answer, or any spend, refuses; none of them settles.
	strict, ok := p.deps.Spends.(unspentEverywhere)
	if !ok {
		return ErrReplacement
	}
	for _, coin := range item.Original.Funding {
		if !strict.CheckUnspentEverywhere(ctx, coin, "") {
			return ErrReplacement
		}
	}
	return nil
}

// originalRefusal refuses an original proven mined here, one whose fetched
// merkle path local headers do not confirm, and, by the dedicated status
// check of its journal txid, one a configured source reports mined or that
// no configured source answers for cleanly. Only StatusClean lets the strict
// spend checks run. A report only vetoes this attempt; it never settles, and
// nothing is remembered for the next attempt.
func (p *Poster) originalRefusal(ctx context.Context, id string) error {
	if p.deps.Proofs != nil {
		evidence := p.fetchProof(ctx, id)
		if p.depth(ctx, evidence) > 0 {
			return ErrReplacement
		}
		if evidence.tx != nil {
			return ErrReportedMined
		}
	}
	status := StatusUnavailable
	if p.deps.Status != nil {
		status = p.deps.Status.OriginalStatus(ctx, id)
	}
	switch status {
	case StatusClean:
		return nil
	case StatusMinedReported:
		return ErrReportedMined
	}
	return ErrStatusUnavailable
}

// OriginalStatus is the offline status check's verdict on the original.
type OriginalStatus int

const (
	// StatusUnavailable: no configured status source answered cleanly.
	StatusUnavailable OriginalStatus = iota
	// StatusClean: a configured source answered for the txid and none
	// indicated mined.
	StatusClean
	// StatusMinedReported: a configured source's answer for the txid
	// indicated mined in any form.
	StatusMinedReported
)

// StatusChecker asks every configured status-capable source about a txid,
// needing no raw bytes.
type StatusChecker interface {
	OriginalStatus(context.Context, string) OriginalStatus
}

type unspentEverywhere interface {
	CheckUnspentEverywhere(context.Context, string, string) bool
}

func recoveryError(marker recoveryProgress) error {
	if marker.Stage == recoveryFreed {
		return ErrCoinFreed
	}
	return ErrOffline
}

func (p *Poster) saveRecovery(path string, marker recoveryProgress) error {
	data, err := json.Marshal(marker)
	if err != nil || len(data) > ByteCap {
		return ErrNotWritten
	}
	return p.sync.write(path, data)
}

// RecoveryCoinFreed reports an interrupted release without a saved replacement.
func RecoveryCoinFreed(dir, key string) bool {
	marker, err := readRecovery(filepath.Join(dir, recoveryMarker))
	return err == nil && marker.Key == key && marker.Stage == recoveryFreed
}

func completeRestoration(path string) (string, error) {
	if _, err := finishRecovery(path, ""); err != nil {
		return "", err
	}
	return "", ErrClaimRestored
}

func finishRecovery(path, txid string) (string, error) {
	if os.Remove(path) != nil || syncDir(filepath.Dir(path)) != nil {
		return "", ErrDurability
	}
	return txid, nil
}

func sameCandidate(a, b Candidate) bool {
	return a.TxID == b.TxID && a.Reference == b.Reference && bytes.Equal(a.Signed, b.Signed) &&
		slices.Equal(a.Funding, b.Funding) && slices.Equal(a.Change, b.Change)
}
