package main

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"

	"github.com/BSVanon/Anvil/internal/bond"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func (rt *nodeRuntime) wireWallet() {
	// Overlay declarations are hosted before wallet wiring prepares named-peer GASP.
	rt.loadSidecars()
	cfg, logger, headerStore, proofStore, broadcaster, arcClient, migrationStarted := rt.cfg, rt.logger, rt.headerStore, rt.proofStore, rt.broadcaster, rt.arcClient, rt.migrationStarted
	v3Eng, gaspTracker, shipStore, slapStore, anvilStore := rt.v3Eng, rt.gaspTracker, rt.shipStore, rt.slapStore, rt.anvilStore

	var identityPubHex string
	var identityPrivKey *ec.PrivateKey
	if cfg.Identity.WIF != "" {
		if ik, err := ec.PrivateKeyFromWif(cfg.Identity.WIF); err == nil {
			identityPubHex = fmt.Sprintf("%x", ik.PubKey().Compressed())
			identityPrivKey = ik
		}
	}

	var bondCheck *bond.Checker
	var nodeWallet *anvilwallet.NodeWallet
	if cfg.Identity.WIF != "" && !nodePostRecoveryInterrupted(cfg.Node.DataDir) {
		walletDir := filepath.Join(cfg.Node.DataDir, "wallet")
		nw, err := anvilwallet.New(cfg.Identity.WIF, walletDir, headerStore, proofStore, broadcaster, arcClient, logger, migrationStarted)
		if err != nil {
			if strings.Contains(err.Error(), "CGO_ENABLED") || strings.Contains(err.Error(), "cgo to work") {
				fatalf("FATAL: binary was built with CGO_ENABLED=0 but the wallet requires CGO.\n"+
					"  Rebuild with: CGO_ENABLED=1 go build -tags nobdk ./cmd/anvil\n"+
					"  Or use: make build\n"+
					"  Error: %v", err)
			}
			log.Printf("wallet init failed (non-fatal): %s", netguard.ErrorClass(err))
		} else {
			nodeWallet = nw
			nodeWallet.SetBondSats(cfg.Wallet.BondSats)
			rt.addCleanup(nodeWallet.Close)
			log.Printf("wallet initialized")
		}
	}
	txFolder, providers, proofFetcher, err := buildTxSources(cfg, arcClient, headerStore, logger)
	if err != nil {
		fatalf("providers: %v", err)
	}
	if nodeWallet != nil {
		// The wallet's tx status and merkle path answers come from upstream
		// evidence, checked against local headers (services_status.go).
		nodeWallet.SetChainEvidence(proofFetcher)
	}
	spends := newSpendVerification(proofStore, proofFetcher, headerStore, txFolder, providers)
	if nodeWallet != nil {
		nodeWallet.SetScanSpendChecker(newSpentRouteWiring(cfg.Spent, spends, logger).checker)
		go nodeWallet.RunAutoScan(context.Background(), 30*time.Minute)
	}
	rt.wireWalletReconcile(nodeWallet, spends) // wallet_reconcile_wire.go
	rt.wireNodePost(nodeWallet, spends, proofFetcher)
	if nodeWallet != nil {
		// The poster and the verified funding sources are ready before either
		// federation loop can create an advert.
		sources := walletMintSources(nodeWallet)
		sources.automatic = openAutomaticAdverts(cfg.Node.DataDir, rt.nodePoster, nodeWallet, identityPrivKey,
			rt.automaticAdvertProofs(spends, proofFetcher))
		sources.automatic.trackers = publicationDeliveryTrackers(cfg)
		sources.automatic.logger = logger
		if err := rt.nodePoster.MigrateLegacyDelivery(); err != nil {
			sources.automatic.blocked = true
			logger.Warn("publication delivery migration pending", "error_class", netguard.ErrorClass(err))
		}
		if rt.overlayBroadcast != nil {
			rt.overlayBroadcast.SetJournaled(sources.automatic.journaled)
		}
		stopFederation, mintGate, startGASP := wireV3FederationMintWithRetention(&rt.advertRetentionBoot, cfg, v3Eng, gaspTracker, shipStore, slapStore, anvilStore,
			nodeWallet.Wallet(), sources, logger, rt.goodNeighbour)
		rt.advertMintGate, rt.startGASP = mintGate, startGASP
		rt.addCleanup(stopFederation)
	}
	if nodeWallet != nil {
		var actionState func(context.Context, []byte, *chainhash.Hash) api.AdvertActionState
		var signedAction func(context.Context, []byte) ([]byte, *chainhash.Hash)
		if rt.headerStore != nil && rt.broadcaster != nil && proofFetcher != nil {
			actionState = func(ctx context.Context, ref []byte, txid *chainhash.Hash) api.AdvertActionState {
				return api.AdvertActionState(nodeWallet.AdvertWithdrawalState(ctx, ref, txid, federation.ManualRevocationLabel))
			}
			signedAction = func(ctx context.Context, ref []byte) ([]byte, *chainhash.Hash) {
				return nodeWallet.AdvertWithdrawalSigned(ctx, ref, federation.ManualRevocationLabel)
			}
		}
		rt.wireAdminAdvertisements(nodeWallet.Wallet(), actionState, signedAction)
	}
	var verifierWallet sdkwallet.Interface
	if nodeWallet != nil {
		verifierWallet = nodeWallet.ServiceWallet()
	}
	certGate, certWatch, stopCertGate := wireCertificateGate(cfg, verifierWallet, spends, logger)
	rt.addCleanup(stopCertGate)

	rt.identityPubHex = identityPubHex
	rt.identityPrivKey = identityPrivKey
	rt.bondCheck = bondCheck
	rt.nodeWallet = nodeWallet
	rt.proofFetcher = proofFetcher
	rt.txFolder = txFolder
	rt.providers = providers
	rt.spends = spends
	rt.certGate = certGate
	rt.certWatch = certWatch
	rt.verifierWallet = verifierWallet
}
