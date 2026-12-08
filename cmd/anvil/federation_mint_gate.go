package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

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

var errMintGated = errors.New("advertisement mint paused")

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
// repair is active, while the last mint is still pending in the wallet and
// younger than twice the advertise interval, and while a failure backoff runs.
// Revokes never ask it. A nil gate never blocks and records nothing.
type advertMintGate struct {
	mu       sync.Mutex
	path     string
	interval time.Duration
	now      func() time.Time
	src      mintSources
	logger   *slog.Logger
	st       mintState
	state    string           // last logged state: "" is open
	expect   []expectedAdvert // the last create's adverts, until the legacy path checks them
}

type expectedAdvert struct {
	protocol overlay.Protocol
	name     string
}

// newAdvertMintGate loads the persisted state from dir (empty dir: no
// persistence). interval is the advertise interval and the backoff base.
func newAdvertMintGate(dir string, interval time.Duration, src *mintSources, logger *slog.Logger) *advertMintGate {
	g := &advertMintGate{interval: interval, now: time.Now, logger: logger}
	if src != nil {
		g.src = *src
	}
	if dir != "" {
		g.path = filepath.Join(dir, mintStateFile)
	}
	g.st = loadMintState(g.path, logger)
	return g
}

// Allow returns nil when a create may go ahead, or a refusal. A refusal makes
// no wallet call to create anything and touches no daily cap.
func (g *advertMintGate) Allow() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	reason := g.reasonLocked()
	g.noteLocked(reason)
	if reason != "" {
		return errMintGated
	}
	return nil
}

func (g *advertMintGate) reasonLocked() string {
	if g.src.repairActive != nil && g.src.repairActive() {
		return mintReasonRepair
	}
	g.readVerdictLocked()
	if g.st.LastTxID != "" && !g.st.Resolved && g.now().Sub(g.st.LastAt) < 2*g.interval {
		return mintReasonPending
	}
	if g.now().Before(g.st.NextAllowed) {
		return mintReasonBackoff
	}
	return ""
}

// readVerdictLocked asks the wallet about the last mint, one txid. Completed
// resets the streak; failed counts once. Pending or unknown changes nothing.
func (g *advertMintGate) readVerdictLocked() {
	if g.st.LastTxID == "" || g.st.Resolved || g.src.verdict == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := g.src.verdict(ctx, g.st.LastTxID)
	if err != nil {
		return
	}
	switch v {
	case wallet.TxVerdictCompleted:
		g.st.Resolved, g.st.Streak, g.st.NextAllowed = true, 0, time.Time{}
		g.saveLocked()
	case wallet.TxVerdictFailed:
		g.st.Resolved = true
		if !g.st.Counted {
			g.st.Counted = true
			g.failLocked()
		} else {
			g.saveLocked()
		}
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
// returned BEEF; one that cannot be read counts as a failure.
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
	g.st.LastTxID, g.st.LastAt, g.st.Resolved, g.st.Counted = txid, g.now(), false, false
	g.expect = g.expect[:0]
	for _, d := range data {
		if d != nil {
			g.expect = append(g.expect, expectedAdvert{d.Protocol, d.TopicOrServiceName})
		}
	}
	g.saveLocked()
}

// RecordSubmitFailure counts a failed submit of the mint with this txid (empty
// means the last mint). A submit of any other transaction, or of a mint already
// counted, changes nothing.
func (g *advertMintGate) RecordSubmitFailure(txid string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.st.LastTxID == "" || (txid != "" && txid != g.st.LastTxID) || g.st.Counted {
		return
	}
	g.st.Counted = true
	g.failLocked()
}

// ConfirmLegacySubmit is called after the canonical engine ran its own create
// and submit. The engine only logs a failed submit, so the gate checks the
// outcome the engine itself acts on: the mint's adverts must now be present.
// An absent one counts as a submit failure.
func (g *advertMintGate) ConfirmLegacySubmit(find func(overlay.Protocol) ([]*advertiser.Advertisement, error)) {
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
			present[expectedAdvert{p, ad.TopicOrService}] = true
		}
	}
	for _, e := range expect {
		if !present[e] {
			g.RecordSubmitFailure("")
			return
		}
	}
}

// confirmLegacyMint runs the legacy path's post-submit check for the engine's
// advertiser, when it carries a gate.
func confirmLegacyMint(eng *engine.Engine) {
	if eng == nil || eng.Advertiser == nil {
		return
	}
	if la, ok := eng.Advertiser.(limitedAdvertiser); ok {
		la.mint.ConfirmLegacySubmit(eng.Advertiser.FindAllAdvertisements)
	}
}
