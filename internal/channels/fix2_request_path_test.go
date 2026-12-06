package channels

import (
	"sync/atomic"
	"testing"
)

// fetchCountingProofs counts every proof fetch next to the status calls.
type fetchCountingProofs struct {
	*testProofs
	fetches atomic.Int64
}

func (p *fetchCountingProofs) FetchBEEF(txid string) ([]byte, string, error) {
	p.fetches.Add(1)
	return p.testProofs.FetchBEEF(txid)
}

// CH2-R2-2: a paid request on a channel that confirmed once and now awaits
// again makes no status call and no proof fetch; it is refused not-credited.
// The payer's status call and the scheduler still re-credit it.
func TestPaidRequestOnAnAwaitingChannelMakesNoNetworkCall(t *testing.T) {
	f := activeChannelFixture(t)
	f.accept(1, 100)
	record, _ := f.store.Get(f.channelID)
	if err := f.service.deactivate(f.channelID, record); err != nil {
		t.Fatal(err)
	}
	counting := &fetchCountingProofs{testProofs: f.proofs}
	f.service.proofs = counting
	f.chain.reject = true // the kept proof no longer verifies, so the old path went to the network
	before := f.proofs.statusCalls.Load()
	_, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)})
	if ErrorCode(err) != CodeNotCredited {
		t.Fatalf("update on an awaiting channel = %v, want %s", err, CodeNotCredited)
	}
	if calls, fetches := f.proofs.statusCalls.Load()-before, counting.fetches.Load(); calls != 0 || fetches != 0 {
		t.Fatalf("the paid request made %d status calls and %d proof fetches", calls, fetches)
	}
	f.chain.reject = false
	if _, err := f.service.StatusFor(f.ctx, f.channelID, f.record.PayerIdentityKey); err != nil {
		t.Fatalf("status call after the headers hold the proof again: %v", err)
	}
	if got, _ := f.store.Get(f.channelID); got.State != StateActive {
		t.Fatalf("the payer's status call did not re-credit: %s", got.State)
	}
}
