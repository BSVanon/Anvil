package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/enginelog"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// mintBackoffCap is the longest wait a failure streak can impose.
const mintBackoffCap = 24 * time.Hour

// Reasons a mint is refused. They appear in the one line logged when the gate
// changes state, and nowhere else.
const (
	mintReasonRepair  = "wallet repair active"
	mintReasonPending = "last advertisement mint still pending in the wallet"
	mintReasonBackoff = "backing off after failed advertisement mints"
)

// advertiseInterval is the advertise interval the sync loops use for secs.
func advertiseInterval(secs int) time.Duration {
	if secs <= 0 {
		secs = 1800
	}
	return time.Duration(secs) * time.Second
}

var errMintGated = enginelog.ErrAdvertMintPaused

// mintSources are the wallet facts the gate reads. Either may be nil: a nil
// repairActive never blocks, and a nil verdict leaves the last mint pending
// until it is old enough not to block.
type mintSources struct {
	repairActive func() bool
	verdict      func(ctx context.Context, txid string) (wallet.TxVerdict, error)
}

// walletMintSources reads the node wallet. A nil wallet gives nil sources.
func walletMintSources(nw *wallet.NodeWallet) *mintSources {
	if nw == nil {
		return nil
	}
	return &mintSources{
		repairActive: func() bool { return nw.ReconcileSnapshot().RepairActive() },
		verdict:      nw.TxVerdict,
	}
}

// advertMintGate decides whether the node may mint SHIP/SLAP advertisements.
// Both advertisement paths share one gate. It refuses a create while the wallet
// repair is active, while a mint of the last cycle is still pending in the
// wallet and younger than twice the advertise interval, and while a failure
// backoff runs. Revokes never ask it. A nil gate never blocks and records
// nothing.
//
// A cycle (StartCycle to EndCycle) is judged once: the first create that
// passes every rule grants the rest of the cycle, so the SHIP and SLAP creates
// of one cycle both go ahead. A granted cycle still stops if repair turns
// active mid-cycle. The pending rule and the backoff judge the next cycle.
type advertMintGate struct {
	mu       sync.Mutex
	path     string
	interval time.Duration
	now      func() time.Time
	src      mintSources
	logger   *slog.Logger
	st       mintState
	state    string           // last logged state: "" is open
	cycle    bool             // inside StartCycle..EndCycle
	granted  bool             // this cycle passed the full check
	fresh    bool             // the next recorded create starts a new set of mints
	expect   []expectedAdvert // the last cycle's adverts, until the legacy path checks them
}

type expectedAdvert struct {
	protocol overlay.Protocol
	name     string
}

// newAdvertMintGate loads the persisted state from dir (empty dir: no
// persistence). interval is the advertise interval and the backoff base.
func newAdvertMintGate(dir string, interval time.Duration, src *mintSources, logger *slog.Logger) *advertMintGate {
	return newAdvertMintGateAt(dir, interval, src, logger, time.Now)
}

func newAdvertMintGateAt(dir string, interval time.Duration, src *mintSources, logger *slog.Logger, now func() time.Time) *advertMintGate {
	g := &advertMintGate{interval: interval, now: now, logger: logger}
	if src != nil {
		g.src = *src
	}
	if dir != "" {
		g.path = filepath.Join(dir, mintStateFile)
	}
	g.st = loadMintState(g.path, logger, now())
	return g
}

// StartCycle opens a cycle on the chosen path; EndCycle closes it.
func (g *advertMintGate) StartCycle() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.cycle, g.granted = true, false
	g.mu.Unlock()
}

func (g *advertMintGate) EndCycle() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.cycle, g.granted = false, false
	g.mu.Unlock()
}

// Allow returns nil when a create may go ahead, or a refusal. A refusal makes
// no wallet call to create anything and touches no daily cap.
func (g *advertMintGate) Allow() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var reason string
	if g.granted {
		if g.repairLocked() {
			reason = mintReasonRepair
		}
	} else if reason = g.reasonLocked(); reason == "" {
		g.fresh = true
		g.expect = g.expect[:0]
		g.granted = g.cycle
	}
	g.noteLocked(reason)
	if reason != "" {
		return errMintGated
	}
	return nil
}

func (g *advertMintGate) repairLocked() bool {
	return g.src.repairActive != nil && g.src.repairActive()
}

func (g *advertMintGate) reasonLocked() string {
	if g.repairLocked() {
		return mintReasonRepair
	}
	g.readVerdictsLocked()
	now := g.now()
	for _, m := range g.st.Mints {
		if m.Verdict == "" && now.Sub(m.At) < 2*g.interval {
			return mintReasonPending
		}
	}
	if now.Before(g.st.NextAllowed) {
		return mintReasonBackoff
	}
	return ""
}

// readVerdictsLocked asks the wallet about each unresolved mint of the last
// cycle, one txid per call. Any failed mint counts once for the cycle. A
// completed wallet verdict resolves pending state only; storage confirmation
// clears the failure backoff.
func (g *advertMintGate) readVerdictsLocked() {
	if g.src.verdict == nil || len(g.st.Mints) == 0 {
		return
	}
	changed, failed := false, false
	for i := range g.st.Mints {
		m := &g.st.Mints[i]
		if m.Verdict == "" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			v, err := g.src.verdict(ctx, m.TxID)
			cancel()
			if err == nil && v == wallet.TxVerdictCompleted {
				m.Verdict, changed = "completed", true
			} else if err == nil && v == wallet.TxVerdictFailed {
				m.Verdict, changed = "failed", true
			}
		}
		failed = failed || m.Verdict == "failed"
	}
	switch {
	case failed && !g.st.Counted:
		g.st.Counted = true
		g.failLocked()
	case changed:
		g.saveLocked()
	}
}

// failLocked adds one failure: the wait doubles from the advertise interval,
// up to the cap.
func (g *advertMintGate) failLocked() {
	g.st.Streak++
	wait := g.interval
	for i := 1; i < g.st.Streak && wait < mintBackoffCap; i++ {
		wait *= 2
	}
	if wait > mintBackoffCap || wait <= 0 {
		wait = mintBackoffCap
	}
	g.st.NextAllowed = g.now().Add(wait)
	g.saveLocked()
}

func (g *advertMintGate) saveLocked() {
	if err := saveMintState(g.path, g.st); err != nil && g.logger != nil {
		g.logger.Warn("advertisement mint gate state not saved", "error", err)
	}
}

// noteLocked logs one line when the gate's state changes. Counts only.
func (g *advertMintGate) noteLocked(reason string) {
	if reason == g.state || g.logger == nil {
		g.state = reason
		return
	}
	g.state = reason
	if reason == "" {
		g.logger.Info("advertisement mints allowed again")
		return
	}
	g.logger.Warn("advertisement mints paused", "reason", reason, "failure_streak", g.st.Streak)
}

// RecordCreateFailure counts a create that errored in the advertiser.
func (g *advertMintGate) RecordCreateFailure() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failLocked()
}

// RecordCreate notes a successful create. The mint's txid comes from the
// returned BEEF; one that cannot be read counts as a failure. The first create
// after a passed check starts a new set of mints, so the set is the last
// cycle's creates.
func (g *advertMintGate) RecordCreate(tagged overlay.TaggedBEEF, data []*advertiser.AdvertisementData) {
	if g == nil {
		return
	}
	txid := ""
	if _, _, id, err := transaction.ParseBeef(tagged.Beef); err == nil && id != nil {
		txid = id.String()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if txid == "" {
		g.failLocked()
		return
	}
	if g.fresh {
		g.st.Mints, g.st.Counted, g.fresh = nil, false, false
	}
	g.st.Mints = append(g.st.Mints, mintRec{TxID: txid, At: g.now()})
	if len(g.st.Mints) > maxCycleMints {
		g.st.Mints = g.st.Mints[len(g.st.Mints)-maxCycleMints:]
	}
	for _, d := range data {
		if d != nil {
			g.expect = append(g.expect, expectedAdvert{d.Protocol, d.TopicOrServiceName})
		}
	}
	g.saveLocked()
}

// RecordSubmitFailure counts a failed submit of a mint of the last cycle (empty
// txid: any of them). A submit of another transaction, or a cycle whose
// failure is already counted, changes nothing.
func (g *advertMintGate) RecordSubmitFailure(txid string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	known := false
	for _, m := range g.st.Mints {
		known = known || txid == "" || m.TxID == txid
	}
	if !known || g.st.Counted {
		return
	}
	g.st.Counted = true
	g.failLocked()
}

// RecordSubmitSuccess clears failure backoff only for a mint this gate knows
// was stored. An empty txid is the legacy path's all-expected-adverts check.
func (g *advertMintGate) RecordSubmitSuccess(txid string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	known := txid == ""
	for _, m := range g.st.Mints {
		known = known || m.TxID == txid
	}
	if !known || (g.st.Streak == 0 && g.st.NextAllowed.IsZero()) {
		return
	}
	g.st.Streak, g.st.NextAllowed = 0, time.Time{}
	g.saveLocked()
}

// doctorState is a non-mutating snapshot of the gate's current pause and
// backoff state.
func (g *advertMintGate) doctorState() (string, int, time.Time) {
	if g == nil {
		return "", 0, time.Time{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	reason := ""
	switch {
	case g.repairLocked():
		reason = mintReasonRepair
	default:
		now := g.now()
		for _, m := range g.st.Mints {
			if m.Verdict == "" && now.Sub(m.At) < 2*g.interval {
				reason = mintReasonPending
				break
			}
		}
		if reason == "" && now.Before(g.st.NextAllowed) {
			reason = mintReasonBackoff
		}
	}
	return reason, g.st.Streak, g.st.NextAllowed
}

// ConfirmLegacySubmit is called after the canonical engine ran its own create
// and submit, whatever the outcome of the sync. The engine only logs a failed
// submit, so the gate checks the outcome the engine itself acts on, with its
// own test (engine.go:916): the advert's topic or service and domain must be
// present. An absent one counts as a submit failure. The expectation is always
// cleared, so a later cycle never judges a stale mint; a lookup error counts
// nothing.
func (g *advertMintGate) ConfirmLegacySubmit(hosting string, find func(overlay.Protocol) ([]*advertiser.Advertisement, error)) {
	if g == nil {
		return
	}
	g.mu.Lock()
	expect := append([]expectedAdvert(nil), g.expect...)
	g.expect = g.expect[:0]
	g.mu.Unlock()
	if len(expect) == 0 {
		return
	}
	present := map[expectedAdvert]bool{}
	for _, p := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		ads, err := find(p)
		if err != nil {
			return // cannot tell: not a failure
		}
		for _, ad := range ads {
			if ad != nil && ad.Domain == hosting {
				present[expectedAdvert{p, ad.TopicOrService}] = true
			}
		}
	}
	for _, e := range expect {
		if !present[e] {
			g.RecordSubmitFailure("")
			return
		}
	}
	g.RecordSubmitSuccess("")
}

// confirmLegacyMint runs the legacy path's post-sync check for the engine's
// advertiser, when it carries a gate.
func confirmLegacyMint(eng *engine.Engine) {
	if eng == nil || eng.Advertiser == nil {
		return
	}
	if la, ok := eng.Advertiser.(limitedAdvertiser); ok {
		la.mint.ConfirmLegacySubmit(eng.HostingURL, eng.Advertiser.FindAllAdvertisements)
	}
}
