package wallet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type sweepingSender struct {
	sweeps int
}

func (s *sweepingSender) SendWaitingTransactions(context.Context, time.Duration) (*wdk.ProcessActionResult, error) {
	return nil, errors.New("not used")
}

func (s *sweepingSender) AbortAbandoned(context.Context) error {
	s.sweeps++
	return nil
}

type plainSender struct{}

func (plainSender) SendWaitingTransactions(context.Context, time.Duration) (*wdk.ProcessActionResult, error) {
	return nil, errors.New("not used")
}

// The service view offers the provider's sweep and keeps the broadcast hook;
// a provider without a sweep leaves the plain view.
func TestServiceWalletOffersProviderSweep(t *testing.T) {
	sender := &sweepingSender{}
	nw := &NodeWallet{services: &AnvilServices{}, storage: sender}
	view := nw.ServiceWallet()
	sweeper, ok := view.(interface{ AbortAbandoned(context.Context) error })
	if !ok {
		t.Fatalf("service wallet %T offers no sweep", view)
	}
	if err := sweeper.AbortAbandoned(context.Background()); err != nil || sender.sweeps != 1 {
		t.Fatalf("sweep = %v, sweeps %d", err, sender.sweeps)
	}
	if _, ok := view.(interface{ RecordBroadcastAcceptance(string) }); !ok {
		t.Fatalf("service wallet %T lost the broadcast hook", view)
	}
	plain := (&NodeWallet{services: &AnvilServices{}, storage: plainSender{}}).ServiceWallet()
	if _, ok := plain.(interface{ AbortAbandoned(context.Context) error }); ok {
		t.Fatalf("service wallet %T offers a sweep its provider lacks", plain)
	}
}
