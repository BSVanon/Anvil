package main

import (
	"context"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// wireCertificateGate starts the shared verifier only for a configured
// policy, returning its Watcher too. The Watcher gets spends' verifier and
// providers when it is built, and the gate gets the same verifier for its
// own background revocation check, before anything can call Check: one
// verifier, not two drifting copies, and the provider list (with its
// gates and 429 back-off) every other caller in the process shares. A nil
// spends leaves the Watcher on its built-in WhatsOnChain client, refusing
// every claimed spend.
func wireCertificateGate(cfg *config.Config, verifierWallet wallet.Interface, spends *spendVerification, logger *slog.Logger) (*certgate.Gate, *spendwatch.Watcher, func()) {
	if cfg == nil || !cfg.CertGate.Enabled() {
		return nil, nil, func() {}
	}
	watchCfg := spendwatch.Config{MaxWatched: spendwatch.DefaultMaxWatched, Logger: logger}
	if spends != nil {
		watchCfg.Verifier, watchCfg.Providers = spends.verify, spends.providers
	}
	watch := spendwatch.New(watchCfg)
	gate, err := certgate.New(certgate.Config{
		Certifiers: cfg.CertGate.Certifiers, Types: cfg.CertGate.Types,
		RevealFields: cfg.CertGate.RevealFields, AllowUnrevocable: cfg.CertGate.AllowUnrevocable,
		RevocationCheck: cfg.CertGate.RevocationCheck, Recheck: cfg.CertGate.RevocationRecheckDuration(),
		Wallet: verifierWallet, Watcher: watch,
	})
	if err != nil {
		panic(err)
	}
	if spends != nil {
		gate.SetSpendVerifier(spends.verify)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go watch.Run(ctx)
	return gate, watch, cancel
}

func wireAPICertificateGate(cfg *config.Config, gate *certgate.Gate, logger *slog.Logger) api.CertificateAdmission {
	admission := api.CertificateAdmission{
		Gate: gate, RequireSender: cfg.CertGate.SenderRequired,
		PaymentPaths: append([]string(nil), cfg.CertGate.Payments.Paths...),
	}
	if gate != nil && cfg.CertGate.RegistrationAllowed {
		registration := gateway.NewRegistrar(
			cfg.Gateway.SitesFile,
			gateway.RegistrationFile(cfg.Node.DataDir),
			cfg.Gateway.APIHost,
			gate,
			logger,
		)
		registration.SetLimits(cfg.Gateway.RegistrationPerIdentity, cfg.Gateway.RegistrationTotal)
		admission.Registration = registration
	}
	return admission
}
