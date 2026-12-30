package main

// Starts the gateway's TLS (443) and plain (80) listeners when
// [gateway] is enabled, wired from wireGateway (gateway_wire.go). With
// gateway mode off, wireGateway returns before this is ever called, so
// nothing listens on 80 or 443 at all — the hard constraint this whole
// mechanism exists under.

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gateway"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// startGatewayTLS builds the autocert.Manager and replicated challenge
// cache over router's own policy, then starts the 443 (TLS) and 80
// (ACME http-01 + redirect) listeners in their own goroutines — the same
// fire-and-forget pattern as the existing :9333 API listener goroutine in
// cmdServe (main.go). A listener that fails to bind logs the failure and
// returns from its own goroutine; it never stops the node — the mesh and
// the existing :9333 API listener are a separate goroutine each and keep
// running regardless. Doctor's own "80 and 443 are bound" check is what
// surfaces an unbound port to the operator.
//
// gossipMgr may be nil (mesh disabled, or no identity configured) — in
// that case the cache is built with no outbound sender and no inbound
// hook, which NewCache already treats the same as an empty
// [mesh] allowed_peers: replication is simply off.
func startGatewayTLS(cfg *config.Config, policy *gateway.Policy, router *gateway.Router, counters *gateway.Counters, gossipMgr *anvilgossip.Manager, logger *slog.Logger, register ...func(*http.Server)) *gateway.Cache {
	return startGatewayTLSContext(context.Background(), cfg, policy, router, counters, gossipMgr, logger, register...)
}

func startGatewayTLSContext(ctx context.Context, cfg *config.Config, policy *gateway.Policy, router *gateway.Router, counters *gateway.Counters, gossipMgr *anvilgossip.Manager, logger *slog.Logger, register ...func(*http.Server)) *gateway.Cache {
	cache, start := prepareGatewayTLS(ctx, cfg, policy, router, counters, gossipMgr, logger, gatewayIPCertManager(cfg, logger), register...)
	start()
	return cache
}

func prepareGatewayTLS(ctx context.Context, cfg *config.Config, policy *gateway.Policy, router *gateway.Router, counters *gateway.Counters, gossipMgr *anvilgossip.Manager, logger *slog.Logger, ipCerts *gateway.IPCertManager, register ...func(*http.Server)) (*gateway.Cache, func()) {
	var send gateway.ACMEPeerSender
	if gossipMgr != nil {
		send = gossipMgr.BroadcastACMEChallenge
	}
	acmeDir := filepath.Join(cfg.Node.DataDir, "acme")
	cache := gateway.NewCache(acmeDir, send, policy, cfg.Mesh.AllowedPeers, counters)
	warnIfAcmeDirUnwritable(acmeDir, logger)

	if gossipMgr != nil {
		gossipMgr.SetACMEChallengeHook(func(senderPKHex, key string, value []byte, expires time.Time) {
			if err := cache.ApplyReceived(senderPKHex, key, value, expires); err != nil {
				logger.Debug("gateway: refused a replicated ACME challenge entry", "error_class", netguard.ErrorClass(err))
			}
		})
	}

	manager := gateway.NewACMEManager(gateway.ACMEManagerConfig{
		Cache:     cache,
		Policy:    policy,
		APIHost:   cfg.Gateway.APIHost,
		Email:     cfg.Gateway.ACMEEmail,
		Directory: cfg.Gateway.ACMEDirectory,
		AcceptTOS: cfg.Gateway.AcceptTOS,
		Counters:  counters,
	})

	tlsRouter := gatewayTLSRouter(cfg, router, gossipMgr)
	var httpsSrv *http.Server
	if ipCerts == nil {
		httpsSrv = gateway.NewHTTPSServer(cfg.Gateway.HTTPSListen, tlsRouter, manager, counters)
	} else {
		httpsSrv = gateway.NewHTTPSServerWithIPCerts(cfg.Gateway.HTTPSListen, tlsRouter, manager, counters, ipCerts)
	}
	httpSrv := gateway.NewHTTPServerWithAPIIPs(cfg.Gateway.HTTPListen, manager, policy, cfg.Gateway.APIHost, router.APIIPs, ipCerts)
	return cache, func() {
		if len(register) > 0 && register[0] != nil {
			register[0](httpsSrv)
		}
		go func() {
			log.Printf("gateway TLS listening")
			if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				logger.Error("gateway TLS listener stopped", "error_class", netguard.ErrorClass(err))
			}
		}()

		if len(register) > 0 && register[0] != nil {
			register[0](httpSrv)
		}
		go func() {
			log.Printf("gateway ACME/redirect listening")
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("gateway HTTP listener stopped", "error_class", netguard.ErrorClass(err))
			}
		}()
		if ipCerts != nil {
			ipCerts.Start(ctx)
		}
	}
}

// gatewayIPACMEHTTPClient, when set, reaches the IP-certificate ACME directory
// in place of the node's Trusted client. Only tests set it.
var gatewayIPACMEHTTPClient *http.Client

func gatewayIPCertManager(cfg *config.Config, logger *slog.Logger) *gateway.IPCertManager {
	if cfg.Gateway.IPTLS != "acme" {
		return nil
	}
	manager, err := gateway.NewIPCertManager(gateway.IPCertConfig{
		DataDir: cfg.Node.DataDir, IPs: cfg.Gateway.APIIPs,
		Directory: cfg.Gateway.IPACMEDirectory, Profile: cfg.Gateway.IPACMEProfile,
		Email: cfg.Gateway.ACMEEmail, AcceptTOS: cfg.Gateway.AcceptTOS, Logger: logger,
		HTTPClient: gatewayIPACMEHTTPClient,
	})
	if err != nil {
		logger.Error("gateway: could not initialize IP certificates", "error_class", netguard.ErrorClass(err), fixedReasonAttr(err))
	}
	return manager
}

func gatewayTLSRouter(cfg *config.Config, base *gateway.Router, gossipMgr *anvilgossip.Manager) *gateway.Router {
	httpsRouter := *base
	if gatewayTLSMeshServed(cfg, gossipMgr != nil) {
		httpsRouter.Mesh = gossipMgr.MeshHandler()
	}
	return &httpsRouter
}

func gatewayTLSMeshServed(cfg *config.Config, identityUsable bool) bool {
	return cfg != nil && cfg.Gateway.HTTPSListen != "" && identityUsable
}

// warnIfAcmeDirUnwritable logs one clear, non-fatal error naming the fix
// when dir already exists but this process can't write into it — the
// state doctorAcmeDirOwnershipAndMode (doctor_gateway.go) reports lazily,
// on demand, but which the daemon itself only discovers the hard way,
// the first time it tries to write a certificate or an error note,
// unless checked here at start. Checked with a real, throwaway write
// rather than an owner/mode comparison, so it also catches a cause
// doctor's own check doesn't: a directory that's 0700 and anvil-owned on
// disk but unwritable for another reason (a read-only bind mount, a
// filesystem gone read-only after a fault, an ACL).
//
// A directory that doesn't exist yet is NewCache's own job, moments ago,
// and is never reported here — this only ever fires for a directory a
// previous run, or an operator, already created.
func warnIfAcmeDirUnwritable(dir string, logger *slog.Logger) {
	if _, err := os.Stat(dir); err != nil {
		return
	}
	if err := probeWritable(dir); err != nil {
		logger.Error("gateway: acme directory exists but this process cannot write to it — certificates can never be issued or renewed until this is fixed",
			"fix", "check that [node].data_dir/acme is writable by anvil, owned by anvil and has mode 0700", "error_class", netguard.ErrorClass(err), fixedReasonAttr(err))
	}
}

// probeWritable reports whether dir can be written to by this process,
// by creating and immediately removing one throwaway file inside it.
// This process never chowns or chmods the directory itself — see
// warnIfAcmeDirUnwritable's doc comment; the one-line fix it logs is for
// an operator to run by hand, the same division of labour as doctor's
// own report-only ownership and mode check.
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}
