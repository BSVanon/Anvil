package headers

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
)

// What /status reports about the header rules and the stored chain, under
// headers.rules and headers.checkpoint, and the log lines that go with it.
// Nothing here rejects a header or stops sync. Damage in the stored headers
// the rules read only shortens their window (window.go), and a stored chain
// that disagrees with the checkpoint keeps syncing. Both are reported loudly
// instead: an ERROR log line, a /status warning, and an `anvil doctor` offer
// to rebuild the header store.

// Rule names, as RuleViolation.Rule lists them.
const (
	ruleTargetRange = "target_range"     // ErrTargetOutOfRange
	ruleCheckpoint  = "checkpoint"       // ErrCheckpointMismatch
	ruleFloor       = "difficulty_floor" // ErrDifficultyFloor
)

// Kinds of damage, as StoreDamage.Kind reports them.
const (
	damageMissing     = "missing"     // no header stored at a height below the tip
	damageUnreadable  = "unreadable"  // the database returned an error
	damageUndecodable = "undecodable" // the stored bytes are not a header
	damageUnlinked    = "unlinked"    // the header is not the one the header above it links to
)

// These errors identify the damage in fixed /status text (publicErrorText).
var (
	errNotStored   = errors.New("no header stored at this height")
	errUndecodable = errors.New("stored header cannot be decoded")
	errUnlinked    = errors.New("stored header is not the block the header above it links to")
)

// textStorageError is the /status text for any other error reading the store.
const textStorageError = "storage read error (see the node log)"

// publicErrors are the errors whose own text /status may show. Each is fixed
// text that names no header, file or path.
var publicErrors = []error{
	ErrTargetOutOfRange, ErrCheckpointMismatch, ErrDifficultyFloor, ErrPrevHashMismatch,
	errNotStored, errUndecodable, errUnlinked,
}

// publicErrorText is the text /status shows for err, in CheckpointStatus.Error,
// StoreDamage.Error and RuleViolation.Error: the text of the error in
// publicErrors that err wraps, the errNotStored text for a key the database
// does not hold, and textStorageError for anything else. An error from the
// database or the file system can carry a file name, a path or other storage
// detail, so its own text goes only to the log, never to /status, which
// anyone can read.
func publicErrorText(err error) string {
	for _, known := range publicErrors {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	if errors.Is(err, leveldb.ErrNotFound) {
		return errNotStored.Error()
	}
	return textStorageError
}

// PublicErrorText returns the fixed vocabulary suitable for public status
// responses. The original error remains for operator logs.
func PublicErrorText(err error) string {
	return publicErrorText(err)
}

// Checkpoint states, as CheckpointStatus.State reports them.
const (
	CheckpointMatch      = "match"
	CheckpointMismatch   = "mismatch"
	CheckpointUnreadable = "unreadable"
	CheckpointNotReached = "not_reached"
)

// RulesStatus is the /status view of the header rules (headers.rules).
// Counts start at zero when the node starts.
type RulesStatus struct {
	// Mode is "enforce", the default, in which a header that breaks a rule
	// is rejected, or "observe" ([bsv] header_rules_enforce = false), in
	// which it is kept and counted as a violation.
	Mode string `json:"mode"`
	// Violations counts the headers stored in observe mode that broke a
	// rule, once per header however many rules it broke; LastViolation is
	// the most recent.
	Violations    uint64         `json:"violations"`
	LastViolation *RuleViolation `json:"last_violation,omitempty"`
	// Damage is the most recent damage found in the stored headers the
	// rules read below a new batch. The rules skip what they cannot use,
	// and a header rebuild repairs it.
	Damage *StoreDamage `json:"damage,omitempty"`
}

// RuleViolation describes a header stored in observe mode that broke one or
// more rules.
type RuleViolation struct {
	Height uint32 `json:"height"`
	Hash   string `json:"hash"`
	// Rule lists every rule the header broke, comma-separated, in the order
	// they are checked: "target_range", "checkpoint", "difficulty_floor".
	Rule string `json:"rule"`
	// Error is the fixed text (publicErrorText) of each rule in Rule, joined
	// by "; ".
	Error string `json:"error"`
	At    string `json:"at"`
}

// StoreDamage describes a stored header the rules could not use.
type StoreDamage struct {
	Height uint32 `json:"height"`
	Kind   string `json:"kind"`  // "missing", "unreadable", "undecodable" or "unlinked"
	Error  string `json:"error"` // fixed text (publicErrorText); the log has the full error
	At     string `json:"at"`
}

// CheckpointStatus is the /status view of the checkpoint
// (headers.checkpoint): whether the stored block at the checkpoint height is
// the checkpoint block.
type CheckpointStatus struct {
	Height uint32 `json:"height"`
	Hash   string `json:"hash"`
	// OK is true when the stored block is the checkpoint block and false
	// when it is another block. It is null when that is not known: the tip
	// is below the checkpoint height, or the stored block cannot be read.
	OK         *bool  `json:"ok"`
	State      string `json:"state"`                 // "match", "mismatch", "unreadable" or "not_reached"
	StoredHash string `json:"stored_hash,omitempty"` // the stored block, on a mismatch
	// Error says why the stored block could not be read, in fixed text
	// (publicErrorText); the log has the full error.
	Error string `json:"error,omitempty"`
}

// ruleViolation and storeDamage are what one batch's rule check found; they
// are recorded once the store lock is released (finishRuleCheck).
type ruleViolation struct {
	height uint32
	hash   chainhash.Hash
	rule   string
	err    error
}

type storeDamage struct {
	height uint32
	kind   string
	err    error
}

// maxLoggedDamage bounds how many distinct damaged heights are each logged
// once. Damage past it still shows in /status.
const maxLoggedDamage = 256

// healthMonitor holds what /status reports under headers.rules, and logs it:
// each distinct damage, and each bad checkpoint state, at ERROR once, and
// violations at WARN at most once per mismatchLogInterval. It logs only after
// its own unlock, and its callers call it only after the store unlock.
type healthMonitor struct {
	mu            sync.Mutex
	violations    uint64
	lastViolation *RuleViolation
	lastViolLog   time.Time
	damage        *StoreDamage
	damageLogged  map[string]bool
	checkpointLog string // the bad checkpoint state last logged; "" when none

	now    func() time.Time
	errorf func(msg string, args ...any)
	warnf  func(msg string, args ...any)
}

func newHealthMonitor() *healthMonitor {
	return &healthMonitor{
		damageLogged: make(map[string]bool),
		now:          time.Now,
		errorf:       func(msg string, args ...any) { slog.Default().Error(msg, args...) },
		warnf:        func(msg string, args ...any) { slog.Default().Warn(msg, args...) },
	}
}

func (m *healthMonitor) recordDamage(d storeDamage) {
	key := fmt.Sprintf("%d/%s", d.height, d.kind)
	m.mu.Lock()
	m.damage = &StoreDamage{Height: d.height, Kind: d.kind, Error: publicerr.Message(d.err, publicErrorText(d.err)), At: m.now().UTC().Format(time.RFC3339)}
	logIt := !m.damageLogged[key] && len(m.damageLogged) < maxLoggedDamage
	if logIt {
		m.damageLogged[key] = true
	}
	m.mu.Unlock()
	if logIt {
		m.errorf("header store damaged: the header rules skip a stored header they cannot use; run anvil doctor to rebuild the header store",
			"height", d.height, "kind", d.kind, "error_class", errclass.ErrorClass(d.err))
	}
}

// violatingHeader is one stored header and every rule it broke, in the order
// the rules ran.
type violatingHeader struct {
	height uint32
	hash   chainhash.Hash
	rules  []string
	public []string // publicErrorText of each error, for /status
}

// groupViolations folds a batch's violations into one entry per header, in
// the order the headers were checked, so a header that broke two rules is
// still one header.
func groupViolations(vs []ruleViolation) []violatingHeader {
	var out []violatingHeader
	at := make(map[chainhash.Hash]int)
	for _, v := range vs {
		i, ok := at[v.hash]
		if !ok {
			i = len(out)
			at[v.hash] = i
			out = append(out, violatingHeader{height: v.height, hash: v.hash})
		}
		out[i].rules = append(out[i].rules, v.rule)
		out[i].public = append(out[i].public, publicerr.Message(v.err, publicErrorText(v.err)))
	}
	return out
}

// recordViolations counts the headers in a stored batch that broke a rule,
// once each, keeps the last for /status, and logs the first.
func (m *healthMonitor) recordViolations(vs []ruleViolation) {
	hs := groupViolations(vs)
	if len(hs) == 0 {
		return
	}
	m.mu.Lock()
	now := m.now()
	m.violations += uint64(len(hs))
	last := hs[len(hs)-1]
	m.lastViolation = &RuleViolation{Height: last.height, Hash: last.hash.String(), Rule: strings.Join(last.rules, ","),
		Error: strings.Join(last.public, "; "), At: now.UTC().Format(time.RFC3339)}
	total := m.violations
	logIt := m.lastViolLog.IsZero() || now.Sub(m.lastViolLog) >= mismatchLogInterval
	if logIt {
		m.lastViolLog = now
	}
	m.mu.Unlock()
	if logIt {
		first := hs[0]
		var rules []string
		for _, rule := range [...]string{ruleTargetRange, ruleCheckpoint, ruleFloor} {
			if slices.Contains(first.rules, rule) {
				rules = append(rules, rule)
			}
		}
		m.warnf("header broke a header rule and was kept (observe mode: [bsv] header_rules_enforce = false)",
			"height", first.height, "rule", strings.Join(rules, ","), "in_batch", len(hs), "violations", total)
	}
}

// noteCheckpoint logs a mismatch or an unreadable checkpoint block once,
// and again only after the state has changed. readErr is the full error that
// made the block unreadable, which only the log shows.
func (m *healthMonitor) noteCheckpoint(st CheckpointStatus, readErr error) {
	key := ""
	switch st.State {
	case CheckpointMismatch:
		key = st.State + " " + st.StoredHash
	case CheckpointUnreadable:
		key = st.State
	}
	m.mu.Lock()
	logIt := key != "" && key != m.checkpointLog
	m.checkpointLog = key
	m.mu.Unlock()
	switch {
	case !logIt:
	case st.State == CheckpointMismatch:
		m.errorf("header store disagrees with the checkpoint: it holds another block at the checkpoint height; run anvil doctor to rebuild the header store",
			"height", st.Height, "stored_hash", st.StoredHash, "checkpoint_hash", st.Hash)
	default:
		m.errorf("header store cannot read its block at the checkpoint height, so it cannot be compared with the checkpoint; run anvil doctor to rebuild the header store",
			"height", st.Height, "kind", damageUnreadable, "error_class", errclass.ErrorClass(readErr))
	}
}

func (m *healthMonitor) snapshot() RulesStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := RulesStatus{Violations: m.violations}
	if m.lastViolation != nil {
		v := *m.lastViolation
		st.LastViolation = &v
	}
	if m.damage != nil {
		d := *m.damage
		st.Damage = &d
	}
	return st
}

// SetRulesEnforced chooses what the store does with a header that breaks a
// header rule (rules.go). True, the default, rejects it. False ([bsv]
// header_rules_enforce = false) keeps it and counts it under headers.rules
// in /status, so the store accepts what v3.6.2 accepted: it still rejects a
// header that does not link, a target that decodes to zero or below, a hash
// above its target, and a chain with less work.
func (s *Store) SetRulesEnforced(enforce bool) {
	s.mu.Lock()
	s.observeRules = !enforce
	s.mu.Unlock()
}

// RulesStatus returns the header rules' mode, the violations kept in observe
// mode, and the latest damage found in the stored headers the rules read.
func (s *Store) RulesStatus() RulesStatus {
	s.mu.RLock()
	observe := s.observeRules
	s.mu.RUnlock()
	st := s.health.snapshot()
	st.Mode = "enforce"
	if observe {
		st.Mode = "observe"
	}
	return st
}

// CheckpointStatus compares the stored block at the highest checkpoint the
// stored tip has reached with that checkpoint: mainnet's one checkpoint, or
// on testnet the highest of its fixed checkpoints at or below the tip (the
// genesis block until the tip reaches the first). NewStore runs it when the
// store opens, and /status each time it is built. A mismatch, or a block
// that cannot be read, is logged at ERROR once, not on every call, and a
// read error is never reported as a mismatch. It changes nothing the store
// accepts: a stored chain that disagrees with the checkpoint keeps syncing,
// and the remedy is a header rebuild (anvil doctor).
func (s *Store) CheckpointStatus() CheckpointStatus {
	s.mu.RLock()
	cp := s.rules.checkpoint
	if s.tip >= cp.height {
		for _, c := range s.rules.fixed {
			if s.tip >= c.height {
				cp = c
			}
		}
	}
	reached := s.tip >= cp.height
	var stored chainhash.Hash
	var err error
	if reached {
		hdr, _, readErr := s.readStoredHeader(cp.height)
		if err = readErr; err == nil {
			stored = hdr.BlockHash()
		}
	}
	s.mu.RUnlock()

	st := CheckpointStatus{Height: cp.height, Hash: cp.hash.String(), State: CheckpointNotReached}
	switch {
	case !reached:
	case err != nil:
		st.State, st.Error = CheckpointUnreadable, publicerr.Message(err, publicErrorText(err))
	case stored == cp.hash:
		ok := true
		st.OK, st.State = &ok, CheckpointMatch
	default:
		ok := false
		st.OK, st.State, st.StoredHash = &ok, CheckpointMismatch, stored.String()
	}
	s.health.noteCheckpoint(st, err)
	return st
}

// finishRuleCheck records what a batch's rule check found, once the store
// lock is released: AddHeaders and ReorgTo defer it before they lock, so
// nothing is logged under the lock. Damage is recorded whether or not the
// batch was stored; the difficulty results and the violations only once it
// was.
func (s *Store) finishRuleCheck(rc *ruleCheck) {
	if rc == nil {
		return
	}
	if rc.damage != nil {
		s.health.recordDamage(*rc.damage)
	}
	if rc.committed {
		s.diff.record(rc.observed)
		s.health.recordViolations(rc.violations)
	}
}
