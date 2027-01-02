package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/opsalert"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/p2p"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	hoststorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkWallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type nodeRuntime struct {
	cfg              *config.Config
	logger           *slog.Logger
	goodNeighbour    *goodneighbour.State
	migrationStarted func(string) error
	headerStore      *headers.Store
	syncer           *headers.Syncer
	proofStore       *spv.ProofStore
	mempool          *txrelay.Mempool
	arcClient        *txrelay.ARCClient
	broadcaster      *txrelay.Broadcaster
	envStore         *envelope.Store
	msgStore         *messaging.Store
	mpool            *mempoolComponents
	overlayDir       *overlay.Directory
	v3Eng            *engine.Engine
	v3Handlers       *v3engine.Handlers
	legacyShim       *legacyshim.Shim
	declaredBoot     operations.State

	advertRetentionBoot error
	identityLookup      *lookups.IdentityLookupService
	messageBoxLookup    *lookups.MessageBoxLookupService
	handleStore         handleStoreOwner

	// Tests can hold or observe the synchronous boot pass.
	runIdentityEvidencePass func(*lookups.IdentityLookupService) error

	sidecars         *sidecar.Registry
	gaspTracker      *gaspstatus.Tracker
	shipStore        *federation.SHIPStorage
	slapStore        *federation.SLAPStorage
	anvilStore       *storage.Storage
	hostStore        *hoststorage.Store // the storage host's object store; nil only when storage is off and no unexpired file remains
	identityPubHex   string
	identityPrivKey  *ec.PrivateKey
	bondCheck        *bond.Checker
	nodeWallet       *wallet.NodeWallet
	nodePoster       *nodepost.Poster
	overlayBroadcast *txrelay.SDKBroadcaster
	advertMintGate   *advertMintGate
	advertOps        *api.AdminAdvertisements
	startGASP        func(gaspDiscoveryPolicy)
	startMesh        func()
	proofFetcher     *spv.ProofFetcher
	channelScheduler *channels.Scheduler
	txFolder         *txsource.FolderSource
	providers        *txsource.Providers
	spends           *spendVerification
	gossipMgr        *anvilgossip.Manager
	messagingPolicy  api.MessagingPolicy
	certGate         *certgate.Gate
	certWatch        *spendwatch.Watcher
	verifierWallet   sdkWallet.Interface
	p2pTxFetcher     *p2p.TxFetcher
	p2pBlockFetcher  *p2p.BlockTxFetcher
	srv              *api.Server
	cleanups         []func()
	configPath       string
	restartCh        chan struct{}
	heartbeat        heartbeatDependencies
	ops              *opsalert.Notifier
	watch            watchRuntime
	// Tests shorten the [ops] timer; zero means the default one.
	opsTestEval    time.Duration
	httpServersMu  sync.Mutex
	httpServers    []*http.Server
	cancelGateway  context.CancelFunc
	gatewayIPCerts *gateway.IPCertManager
}

type heartbeatDependencies struct {
	client         *http.Client
	headersHealthy func() bool
	freeBytes      func(string) (uint64, bool)
}

func (rt *nodeRuntime) addCleanup(cleanup func()) { rt.cleanups = append(rt.cleanups, cleanup) }

func (rt *nodeRuntime) requestRestart() {
	if rt.restartCh == nil {
		rt.restartCh = make(chan struct{}, 1)
	}
	select {
	case rt.restartCh <- struct{}{}:
	default:
	}
}

func (rt *nodeRuntime) close() {
	if rt.cancelGateway != nil {
		rt.cancelGateway()
	}
	if rt.gatewayIPCerts != nil {
		rt.gatewayIPCerts.Wait()
	}
	rt.shutdownHTTPServers()
	for i := len(rt.cleanups) - 1; i >= 0; i-- {
		rt.cleanups[i]()
	}
}
