package main

import (
	"context"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// wireCertificateGate starts the shared verifier only for a configured
// policy, returning its Watcher too: it is constructed here, before the
// trackSource/Providers main.go builds later are available, so
// wireCertificateSpendVerifier gives it a Verifier and Providers once
// those exist (see that call site in main.go).
func wireCertificateGate(cfg *config.Config, verifierWallet wallet.Interface, logger *slog.Logger) (*certgate.Gate, *spendwatch.Watcher, func()) {
	if cfg == nil || !cfg.CertGate.Enabled() {
		return nil, nil, func() {}
	}
	watch := spendwatch.New(spendwatch.Config{MaxWatched: spendwatch.DefaultMaxWatched, Logger: logger})
	gate, err := certgate.New(certgate.Config{
		Certifiers: cfg.CertGate.Certifiers, Types: cfg.CertGate.Types,
		RevealFields: cfg.CertGate.RevealFields, AllowUnrevocable: cfg.CertGate.AllowUnrevocable,
		RevocationCheck: cfg.CertGate.RevocationCheck, Recheck: cfg.CertGate.RevocationRecheckDuration(),
		Wallet: verifierWallet, Watcher: watch,
	})
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go watch.Run(ctx)
	return gate, watch, cancel
}

func wireAPICertificateGate(cfg *config.Config, gate *certgate.Gate, logger *slog.Logger) api.CertificateAdmission {
	admission := api.CertificateAdmission{Gate: gate, RequireSender: cfg.CertGate.SenderRequired}
	if gate != nil && cfg.CertGate.RegistrationAllowed {
		admission.Registration = gateway.NewRegistrar(
			cfg.Gateway.SitesFile,
			gateway.RegistrationFile(cfg.Node.DataDir),
			cfg.Gateway.APIHost,
			gate,
			logger,
		)
	}
	return admission
}

// wireCertificateSpendVerifier gives gate's own background revocation
// check, and watch's Check/poll decision, the same script-verifying
// function built from source — one verifier, not two drifting copies —
// and gives watch the same outside provider list and order every other
// caller in the process shares, so a WhatsOnChain spent-status call from
// either path counts against the one gate and 429 back-off, not a second
// one.
func wireCertificateSpendVerifier(gate *certgate.Gate, watch *spendwatch.Watcher, source certgate.TransactionSource, providers *txsource.Providers, order []string) {
	if gate != nil {
		gate.SetSpendVerifier(certgate.SpendVerifier(source))
	}
	if watch != nil {
		watch.SetVerifier(certgate.SpendVerifier(source))
		watch.SetProviders(providers, order)
	}
}
