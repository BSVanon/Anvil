package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/enginelog"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
)

const faultOperatorToken = "fixture-operator"

type faultNode struct {
	t             *testing.T
	dir           string
	net           *faultNetwork
	rt            *nodeRuntime
	api           *api.Server
	handler       http.Handler
	mempool       *txrelay.Mempool
	journal       *faultJournal
	logs          faultLogBuffer
	passDone      <-chan struct{}
	closing       sync.Mutex
	configure     func(*nodeRuntime)
	beforeOverlay func(*nodeRuntime)
}

func newFaultNode(t *testing.T, dir string, net *faultNetwork, defaultOpen bool) *faultNode {
	t.Helper()
	var journal *faultJournal
	if !defaultOpen {
		journal = &faultJournal{}
	}
	return newFaultNodeWithJournal(t, dir, net, journal)
}

func newFaultNodeWithJournal(t *testing.T, dir string, net *faultNetwork, journal *faultJournal) *faultNode {
	t.Helper()
	n := &faultNode{t: t, dir: dir, net: net, journal: journal}
	n.start()
	return n
}

func (n *faultNode) start() {
	n.t.Helper()
	n.t.Cleanup(n.close)
	n.t.Cleanup(func() { health.Default.SetDeclaredQuotaSource(nil) })
	n.boot()
}

func (n *faultNode) boot() {
	n.t.Helper()
	n.passDone = nil
	hs, err := headers.NewTestStore(filepath.Join(n.dir, "headers"))
	require.NoError(n.t, err)
	if hs.Tip() == 0 {
		overlaytest.SeedFundingBlock(n.t, hs)
	}
	logger := faultDebugLogger(&n.logs)
	cfg := &config.Config{}
	cfg.Node.DataDir = n.dir
	cfg.Overlay.Enabled = true
	n.mempool = txrelay.NewMempool()
	var arc *txrelay.ARCClient
	if n.net != nil {
		arc = n.net.client()
	}
	n.rt = &nodeRuntime{cfg: cfg, logger: logger, headerStore: hs, mempool: n.mempool,
		arcClient: arc, broadcaster: txrelay.NewBroadcaster(n.mempool, arc, logger)}
	n.rt.addCleanup(func() { _ = hs.Close() })
	if n.beforeOverlay != nil {
		n.beforeOverlay(n.rt)
	}
	if n.journal == nil {
		n.rt.wireOverlay()
	} else {
		n.rt.wireOverlay(func(path string) (levelstorage.Storage, error) {
			backing, err := levelstorage.OpenFile(path, false)
			if err != nil {
				return nil, err
			}
			n.rt.addCleanup(func() { _ = backing.Close() })
			return faultDisk{Storage: backing, journal: n.journal}, nil
		})
	}
	n.rt.anvilStore.SetClock(func() time.Time { return time.Unix(1_700_000_000, 0) })
	if n.configure != nil {
		n.configure(n.rt)
	}
	admin := api.AdminConfig{TopicBoot: n.rt.declaredBoot, TopicHealth: health.Default, TopicCompletion: n.rt.anvilStore,
		RepairOverlayCompletion: n.rt.overlayCompletionRepair()}
	if s := n.rt.identityLookup; s != nil {
		admin.Doctor = doctor.Inputs{Configured: true, IdentityIndex: s.IdentityIndexStatus}
		admin.IdentityIndexReady = s.IdentityIndexReady
	}
	n.api = api.NewServer(api.ServerConfig{Logger: logger, HeaderStore: hs, AuthToken: faultOperatorToken, Admin: admin})
	n.rt.v3Handlers.Register(n.api.Mux(), n.api.CorsWrap)
	n.rt.legacyShim.Register(n.api.Mux(), n.api.CorsWrap)
	n.handler = n.api.Handler()
}

func (n *faultNode) close() {
	// An asynchronous shutdown may still own the runtime during test cleanup.
	if !n.closing.TryLock() {
		return
	}
	defer n.closing.Unlock()
	if n.rt != nil {
		n.api.Close()
		n.rt.close()
		n.rt = nil
	}
}

func (n *faultNode) restart() {
	n.close()
	if n.journal != nil {
		n.journal = &faultJournal{}
	}
	n.boot()
}

func (n *faultNode) submit(ctx context.Context, tx *transaction.Transaction, topics []string, mode engine.SumbitMode, parsed bool, cb engine.OnSteakReady) (overlay.Steak, error) {
	n.t.Helper()
	body, err := tx.AtomicBEEF(false)
	require.NoError(n.t, err)
	if parsed {
		beef, _, txid, err := transaction.ParseBeef(body)
		require.NoError(n.t, err)
		return v3engine.SubmitParsedBeef(ctx, n.rt.v3Eng, beef, txid, topics, body, nil, mode, cb)
	}
	return v3engine.Submit(ctx, n.rt.v3Eng, overlay.TaggedBEEF{Beef: body, Topics: topics}, mode, cb)
}

func (n *faultNode) submitHTTP(route string, tx *transaction.Transaction, topics ...string) faultResponse {
	n.t.Helper()
	body, err := tx.AtomicBEEF(false)
	require.NoError(n.t, err)
	return faultRequest(n.t, n.handler, route, body, topics)
}

func (n *faultNode) localAccepted(tx *transaction.Transaction) bool {
	_, ok := n.mempool.Get(tx.TxID().String())
	return ok
}

func faultWriteDeclaration(t *testing.T, dir, topic string, body []byte) {
	t.Helper()
	path := filepath.Join(dir, "topics")
	require.NoError(t, os.MkdirAll(path, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(path, topic+".json"), body, 0o640))
}

// In-process injection is reserved for recoverable I/O errors.
func faultCheckFullDisk(t *testing.T, journal *faultJournal, run func()) {
	t.Helper()
	journal.arm(faultFullDisk, 1, nil)
	run()
	journal.disarm()
	require.True(t, journal.hit, "full disk fault did not reach the journal")
}

func faultCheckRule(rule, detail string, ok bool) error {
	if ok {
		return nil
	}
	return faultViolation{rule: rule, detail: detail}
}

type faultViolation struct {
	rule, detail string
}

func (e faultViolation) Error() string { return e.rule + " " + e.detail }

func faultKeepViolation(result, next error) error {
	return errors.Join(result, next)
}

func faultDebugLogger(out *faultLogBuffer) *slog.Logger {
	return slog.New(goodneighbour.NewRepeatHandler(
		enginelog.Wrap(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})), 0).
		WithRecordLevel(enginelog.OutsideHostLevel))
}

func faultAdmitted(steak overlay.Steak, topic string, index uint32) bool {
	entry := steak[topic]
	return entry != nil && slices.Contains(entry.OutputsToAdmit, index)
}
