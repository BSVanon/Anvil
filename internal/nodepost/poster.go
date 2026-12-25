package nodepost

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

var (
	ErrPending    = errors.New("nodepost_pending")
	ErrProofMoved = errors.New("nodepost_proof_moved")
	ErrNoChange   = errors.New("nodepost_no_change")
	ErrTooLarge   = errors.New("nodepost_manual_too_large")
	ErrNotWritten = errors.New("nodepost_not_written")
	ErrDurability = errors.New("nodepost_durability_unknown")
	ErrInput      = errors.New("nodepost_invalid_candidate")
	ErrOffline    = errors.New("nodepost_offline_recovery_required")
)

const DefaultAlarmBlocks = config.DefaultNodePostAlarmBlocks
const settlementDepth = 6

// Change records the wallet's original change remittance and metadata.
type Change struct {
	Index        uint32 `json:"index"`
	Prefix       string `json:"prefix"`
	Suffix       string `json:"suffix"`
	Sender       string `json:"sender"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// Candidate is a wallet action parked with noSend.
type Candidate struct {
	TxID      string   `json:"txid"`
	Signed    []byte   `json:"signed"`
	Reference string   `json:"reference"`
	Funding   []string `json:"funding"`
	Change    []Change `json:"change,omitempty"`
}

// ProofPin is acquired at the first wallet write and released after the write
// operation completes. A nil release means the proof moved or is too shallow.
type ProofPin func(context.Context) (release func())

type Wallet interface {
	SnapshotChange(context.Context, Candidate) ([]Change, error)
	MergeMined(context.Context, Candidate, []byte, ProofPin) error
	RetireConflict(context.Context, Candidate, string, ProofPin) error
}

type PostingHeaders interface {
	chaintracker.ChainTracker
	PinRootAtDepth(context.Context, *chainhash.Hash, uint32, uint32) func()
}

type Broadcaster interface {
	BroadcastBEEFThroughWalk(context.Context, []byte) (*txrelay.BroadcastResult, error)
}

type SpendChecker interface {
	Check(context.Context, string) (bool, string, error)
}

type ProofFetcher interface {
	FetchBEEFQuiet(context.Context, string) ([]byte, string, error)
}

type Dependencies struct {
	Headers     PostingHeaders
	Proofs      ProofFetcher
	Spends      SpendChecker
	Status      StatusChecker // offline eligibility only
	Broadcaster Broadcaster
	Wallet      Wallet
}

type Poster struct {
	mu            sync.Mutex
	workMu        sync.Mutex
	dir           string
	alarmBlocks   uint32
	deps          Dependencies
	readback      map[string]string // topic to original txid until the alarm is durable
	lastPost      map[string]uint32
	shallow       map[string]proof
	wake          chan struct{}
	sync          journalSync
	advertIDs     atomic.Pointer[map[string]bool]
	legacyBlocked atomic.Bool
	tooLarge      map[string]string // key to the reference whose signed bytes did not fit
	journalFull   map[string]string // key to the reference the shared journal limit refused
	// notAdmitted holds tracker hosts whose delivery was dropped after seven
	// days because the tracker never admitted the advert. It is memory only:
	// it clears on restart or on the next counted delivery to the host.
	notAdmittedMu sync.Mutex
	notAdmitted   map[string]bool
}

func Open(dir string, alarmBlocks uint32, deps Dependencies) *Poster {
	if alarmBlocks == 0 {
		alarmBlocks = DefaultAlarmBlocks
	}
	p := &Poster{dir: dir, alarmBlocks: alarmBlocks, deps: deps,
		readback: make(map[string]string), lastPost: make(map[string]uint32), shallow: make(map[string]proof), wake: make(chan struct{}, 1), sync: diskSync,
		tooLarge: make(map[string]string), journalFull: make(map[string]string)}
	if j, err := readJournal(filepath.Join(dir, journalName)); err == nil {
		p.rememberAdverts(j)
	}
	return p
}

func (p *Poster) load() (journal, error) {
	if RecoveryInterrupted(p.dir) {
		return journal{}, ErrOffline
	}
	j, err := readJournal(filepath.Join(p.dir, journalName))
	if err != nil {
		return journal{}, err
	}
	if (len(j.Entries) != 0 || len(j.Receipts) != 0 || len(j.Published) != 0) && syncDir(p.dir) != nil {
		return journal{}, ErrDurability
	}
	return j, nil
}

func (p *Poster) persist(j journal) error {
	err := p.sync.saveJournal(filepath.Join(p.dir, journalName), j)
	if err == nil || errors.Is(err, ErrDurability) {
		p.rememberAdverts(j)
	}
	return err
}

func (p *Poster) Submit(ctx context.Context, key string, signed []byte, reference string, funding []string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	lock, err := lockJournal(p.dir)
	if err != nil {
		return "", ErrNotWritten
	}
	defer lock.Close()
	j, err := p.load()
	if err != nil {
		return "", ErrNotWritten
	}
	index := slices.IndexFunc(j.Entries, func(item record) bool { return item.Key == key })
	if index >= 0 {
		entry := j.Entries[index]
		if entry.Stage != StageIntent || entry.AbortPending || entry.Intent.Reference != reference {
			return "", ErrPending
		}
	}
	tx, err := atomicSubject(signed)
	if err != nil || !validKey(key) {
		return "", ErrInput
	}
	c := Candidate{TxID: tx.TxID().String(), Signed: slices.Clone(signed), Reference: reference, Funding: slices.Clone(funding)}
	if !c.valid() || p.deps.Wallet == nil || p.deps.Headers == nil {
		return "", ErrInput
	}
	c.Change, err = p.deps.Wallet.SnapshotChange(ctx, c)
	if err != nil || !c.valid() {
		return "", ErrInput
	}
	if len(c.Change) == 0 {
		return "", ErrNoChange
	}
	height, err := p.deps.Headers.CurrentHeight(ctx)
	if err != nil || height == 0 {
		return "", ErrNotWritten
	}
	if index < 0 {
		j.Entries = append(j.Entries, postingRecord(key, height, c))
	} else {
		entry := &j.Entries[index]
		entry.Stage, entry.Started, entry.Original = StageSigned, height, c
		if entry.Kind == ManualWithdrawal && !j.manualFits(manualByteCap-manualHeadroom) {
			// These signed bytes cannot fit; nothing was written. Only the
			// caller knows whether this action could already have been posted.
			p.tooLarge[key] = reference
			return "", ErrTooLarge
		}
		// A withdrawal handed off by its parent's removal has Parent cleared.
		// One still naming a missing parent came from an incomplete restore.
		if parent := entry.Intent.Parent; parent != "" {
			if !slices.ContainsFunc(j.Entries, func(e record) bool { return e.Key == parent }) ||
				!validWithdrawalParent(j.Entries, *entry.Intent) {
				return "", ErrPending
			}
			j.recordWithdrawal(*entry.Intent)
		}
	}
	if !j.valid() {
		return "", ErrPending
	}
	if !journalFits(j) {
		if index >= 0 {
			// Nothing was written; the held intent waits, and doctor names it.
			p.journalFull[key] = reference
		}
		return "", ErrNotWritten
	}
	if err := p.persist(j); err != nil {
		return "", err
	}
	delete(p.tooLarge, key)
	delete(p.journalFull, key)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return c.TxID, nil
}

func (p *Poster) Pending(key string) bool {
	_, pending, err := p.Status(key)
	return pending || err != nil
}

type Status struct {
	Key            string
	TxID           string
	Replacement    string
	Funding        []string
	StartHeight    uint32
	ReadbackFailed bool
}

func statusOf(item record) Status {
	s := Status{Key: item.Key, TxID: item.Original.TxID, Funding: item.Original.Funding,
		StartHeight: item.Started, ReadbackFailed: item.ReadbackFailed}
	if item.Replacement != nil {
		s.Replacement = item.Replacement.TxID
	}
	return s
}

func (p *Poster) Status(key string) (Status, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, err := p.load()
	if err != nil {
		return Status{}, false, ErrDurability
	}
	for _, item := range j.Entries {
		if item.Key == key {
			item.ReadbackFailed = item.ReadbackFailed || p.readback[item.Key] == item.Original.TxID
			return statusOf(item), true, nil
		}
	}
	return Status{}, false, nil
}

// Run checks for proof arrivals and posts each unmined candidate once per local
// block height, as well as on process restart. It returns when ctx ends.
func (p *Poster) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	tips := make(chan uint32, 1)
	if h, ok := p.deps.Headers.(interface{ SubscribeTip(chan uint32) func() }); ok {
		defer h.SubscribeTip(tips)()
	}
	for ctx.Err() == nil {
		_ = p.Process(ctx)
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		case <-ticker.C:
		case <-tips:
		}
	}
}

// Process runs one pass. All wallet mutations are preceded by a durable load
// and a fresh check of the proof against local headers.
func (p *Poster) Process(ctx context.Context) error {
	p.workMu.Lock()
	defer p.workMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	lock, err := lockJournal(p.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	j, err := p.load()
	if err != nil || !slices.ContainsFunc(j.Entries, func(item record) bool {
		return item.Stage == StageSigned || item.awaitsLegacySettlement()
	}) {
		return err
	}
	if p.deps.Headers == nil || p.deps.Broadcaster == nil || p.deps.Wallet == nil || p.deps.Proofs == nil {
		return ErrInput
	}
	height, err := p.deps.Headers.CurrentHeight(ctx)
	if err != nil || height == 0 {
		return ErrDurability
	}
	if err := p.settleLegacy(ctx, &j, height); err != nil {
		return err
	}
	var alarmErr error
	saveAlarm := func(i int) error {
		item := &j.Entries[i]
		p.readback[item.Key] = item.Original.TxID
		item.ReadbackFailed = true
		err := p.persist(j)
		if errors.Is(err, ErrNotWritten) {
			// Keep the alarm in memory and keep processing other entries.
			item.ReadbackFailed = false
			alarmErr = err
			return nil
		}
		if err == nil {
			delete(p.readback, item.Key)
		}
		return err
	}
	for i := 0; i < len(j.Entries); {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		item := j.Entries[i]
		if item.Stage != StageSigned {
			i++
			continue
		}
		remembered := !item.ReadbackFailed && p.readback[item.Key] == item.Original.TxID
		if remembered {
			if err := saveAlarm(i); err != nil {
				return err
			}
		}
		delete(p.shallow, item.Key)
		outcome, failed := p.processRecord(ctx, height, item)
		switch {
		case outcome != "":
			delete(p.shallow, item.Key)
			if item.Kind == postingOnly {
				j.Entries = slices.Delete(j.Entries, i, i+1)
			} else {
				entry := &j.Entries[i]
				entry.Stage, entry.Outcome, entry.ReadbackFailed = StageSettled, outcome, false
				if outcome != entry.Original.TxID {
					if entry.Replacement != nil && outcome == entry.Replacement.TxID {
						entry.FirstSeen = time.Now().UTC()
					}
					entry.LocalAdmitted = false
					for t := range entry.Trackers {
						entry.Trackers[t].Delivered = false
					}
				}
				switch {
				case entry.Withdrawal() && entry.SettledAsOurs():
					j.forgetSpent(entry.Original.Funding)
				case entry.Lost():
					// Nothing will be delivered; the entry only keeps coverage.
					entry.Trackers = nil
				}
				i++
			}
			delete(p.lastPost, item.Original.TxID)
			if item.Replacement != nil {
				delete(p.lastPost, item.Replacement.TxID)
			}
		case failed && !item.ReadbackFailed && !remembered:
			if err := saveAlarm(i); err != nil {
				return err
			}
			i++
			continue
		default:
			i++
			continue
		}
		if err := p.persist(j); err != nil {
			return err
		}
		delete(p.readback, item.Key)
	}
	return alarmErr
}
