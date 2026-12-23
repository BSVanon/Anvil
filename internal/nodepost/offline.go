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
)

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
// candidate. The returned operation checkpoints nil after releasing the coin
// and the signed candidate before committing the release and new claim.
type PrepareReplacement func(context.Context, Candidate, *Candidate, bool) (func(context.Context, func(*Candidate) error) (Candidate, error), error)

// ReplaceOffline requires the exclusive daemon lock to be held before opening
// the wallet. It resumes a durable marker for this key, if present.
func (p *Poster) ReplaceOffline(ctx context.Context, lock *DirLock, key string, prepare PrepareReplacement) (string, error) {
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
	if i < 0 || j.Entries[i].Stage != StageSigned || len(j.Entries[i].Original.Funding) != 1 {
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
	if marker.Stage == recoverySaved {
		return "", ErrOffline
	}
	fresh := marker.Key == ""
	if fresh && !p.replacementAllowed(ctx, *item) {
		return "", ErrReplacement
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

func (p *Poster) replacementAllowed(ctx context.Context, item record) bool {
	if item.ReadbackFailed || p.readback[item.Key] == item.Original.TxID || p.deps.Headers == nil {
		return false
	}
	height, err := p.deps.Headers.CurrentHeight(ctx)
	if err != nil || elapsed(height, item.Started) < p.alarmBlocks {
		return false
	}
	if p.deps.Proofs != nil && p.depth(ctx, p.fetchProof(ctx, item.Original.TxID)) > 0 {
		return false
	}
	if p.deps.Spends != nil {
		spent, _, err := p.deps.Spends.Check(ctx, item.Original.Funding[0])
		return err == nil && !spent
	}
	return true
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
