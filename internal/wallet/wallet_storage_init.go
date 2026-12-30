package wallet

import (
	"context"
	"fmt"
	"sync"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// initializingWalletStorage retries initialization until it succeeds, before
// any wallet operation can trigger the toolbox manager's lazy MakeAvailable.
// The node uses a single, fixed storage provider for this manager.
type initializingWalletStorage struct {
	wdk.WalletStorage
	mu       sync.Mutex
	settings *wdk.TableSettings
	node     *NodeWallet
}

func (s *initializingWalletStorage) MakeAvailable(ctx context.Context) (*wdk.TableSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings == nil {
		settings, err := s.WalletStorage.MakeAvailable(ctx)
		if err != nil {
			return nil, err
		}
		s.settings = settings
	}
	return s.settings, nil
}

func (s *initializingWalletStorage) ready(ctx context.Context) error {
	if _, err := s.MakeAvailable(ctx); err != nil {
		return fmt.Errorf("failed to get user authentication: %w", err)
	}
	return nil
}

func (s *initializingWalletStorage) GetAuth(ctx context.Context) (wdk.AuthID, error) {
	if _, err := s.MakeAvailable(ctx); err != nil {
		return wdk.AuthID{}, fmt.Errorf("failed to make storage available: %w", err)
	}
	return s.WalletStorage.GetAuth(ctx)
}

type internalizedTransactionKey struct{}

func (s *initializingWalletStorage) InternalizeAction(ctx context.Context, args wdk.InternalizeActionArgs) (*wdk.InternalizeActionResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	// Internalize can post a received transaction using this context.
	return s.WalletStorage.InternalizeAction(context.WithValue(ctx, internalizedTransactionKey{}, true), args)
}

func (s *initializingWalletStorage) CreateAction(ctx context.Context, args wdk.ValidCreateActionArgs) (*wdk.StorageCreateActionResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	if s.node != nil {
		if err := s.node.checkAdvertSendWith(ctx, primitives.TXIDHexStrings(args.Options.SendWith).ToStringSlice()); err != nil {
			return nil, err
		}
		fundingCtx, unlock, err := s.node.lockAdvertFundingSelection(ctx, args)
		if err != nil {
			return nil, err
		}
		defer unlock()
		ctx = fundingCtx
	}
	return s.WalletStorage.CreateAction(ctx, args)
}

func (s *initializingWalletStorage) ProcessAction(ctx context.Context, args wdk.ProcessActionArgs) (*wdk.ProcessActionResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	if s.node != nil {
		if err := s.node.checkAdvertProcess(ctx, args); err != nil {
			return nil, err
		}
	}
	return s.WalletStorage.ProcessAction(ctx, args)
}

func (s *initializingWalletStorage) InsertCertificateAuth(ctx context.Context, cert *wdk.TableCertificateX) (uint, error) {
	if err := s.ready(ctx); err != nil {
		return 0, err
	}
	return s.WalletStorage.InsertCertificateAuth(ctx, cert)
}

func (s *initializingWalletStorage) RelinquishCertificate(ctx context.Context, args wdk.RelinquishCertificateArgs) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.WalletStorage.RelinquishCertificate(ctx, args)
}

func (s *initializingWalletStorage) RelinquishOutput(ctx context.Context, args wdk.RelinquishOutputArgs) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.WalletStorage.RelinquishOutput(ctx, args)
}

func (s *initializingWalletStorage) ListCertificates(ctx context.Context, args wdk.ListCertificatesArgs) (*wdk.ListCertificatesResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	return s.WalletStorage.ListCertificates(ctx, args)
}

func (s *initializingWalletStorage) ListOutputs(ctx context.Context, args wdk.ListOutputsArgs) (*wdk.ListOutputsResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	return s.WalletStorage.ListOutputs(ctx, args)
}

func (s *initializingWalletStorage) ListActions(ctx context.Context, args wdk.ListActionsArgs) (*wdk.ListActionsResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	return s.WalletStorage.ListActions(ctx, args)
}

func (s *initializingWalletStorage) AbortAction(ctx context.Context, args wdk.AbortActionArgs) (*wdk.AbortActionResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	return s.WalletStorage.AbortAction(ctx, args)
}

func (s *initializingWalletStorage) FindOutputBasketsAuth(ctx context.Context, filters wdk.FindOutputBasketsArgs) (wdk.TableOutputBaskets, error) {
	if err := s.ready(ctx); err != nil {
		return wdk.TableOutputBaskets{}, err
	}
	return s.WalletStorage.FindOutputBasketsAuth(ctx, filters)
}

func (s *initializingWalletStorage) FindOutputsAuth(ctx context.Context, filters wdk.FindOutputsArgs) (wdk.TableOutputs, error) {
	if err := s.ready(ctx); err != nil {
		return wdk.TableOutputs{}, err
	}
	return s.WalletStorage.FindOutputsAuth(ctx, filters)
}

func (s *initializingWalletStorage) ListTransactions(ctx context.Context, args wdk.ListTransactionsArgs) (*wdk.ListTransactionsResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	return s.WalletStorage.ListTransactions(ctx, args)
}

func (s *initializingWalletStorage) GetBalance(ctx context.Context, basket string) (uint64, error) {
	if err := s.ready(ctx); err != nil {
		return 0, err
	}
	return s.WalletStorage.GetBalance(ctx, basket)
}
