package channels

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func replaceExpiredChannel(t *testing.T, fixture *channelFixture) string {
	t.Helper()
	oldOwner := fixture.record.PayerIdentityKey
	fixture.service.config.OpenExpirySeconds = 1
	fixture.service.now = func() time.Time { return time.Unix(fixture.record.OpenedAt+2, 0) }
	newOwner := fixedKey(60).PubKey().ToDERHex()
	_, err := fixture.service.Open(fixture.ctx, OpenRequest{
		ChannelID: fixture.channelID, PayerIdentityKey: newOwner,
		DepositTxID: strings.Repeat("61", 32), DepositValue: 10_000,
		RefundLockTime: 150, Fee: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	record, ok := fixture.store.Get(fixture.channelID)
	if !ok || record.PayerIdentityKey != newOwner || record.PayerIdentityKey == oldOwner {
		t.Fatalf("replacement channel = %+v", record)
	}
	return newOwner
}

func TestFundAndReissueRecheckPayerAfterExpiredIDReplacement(t *testing.T) {
	for _, operation := range []string{"fund", "reissue"} {
		t.Run(operation, func(t *testing.T) {
			fixture := newChannelFixture(t, 1)
			oldOwner := fixture.record.PayerIdentityKey
			authorized := make(chan struct{})
			resume := make(chan struct{})
			result := make(chan error, 1)
			go func() {
				if err := fixture.service.Authorize(fixture.channelID, oldOwner); err != nil {
					result <- err
					return
				}
				close(authorized)
				<-resume
				if operation == "fund" {
					_, err := fixture.service.Fund(fixture.ctx, fixture.channelID, oldOwner, fixture.fundBEEF)
					result <- err
					return
				}
				_, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, oldOwner, fixture.proofBEEF, 0)
				result <- err
			}()
			<-authorized
			replaceExpiredChannel(t, fixture)
			close(resume)
			if err := <-result; ErrorCode(err) != CodeUnknownChannel {
				t.Fatalf("stale authorized %s = %v", operation, err)
			}
		})
	}
}

func TestStatusRechecksPayerUnderLockAfterExpiredIDReplacement(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	oldOwner := fixture.record.PayerIdentityKey
	checkedOwner := make(chan struct{})
	resume := make(chan struct{})
	fixture.service.beforeStatusLock = func() {
		close(checkedOwner)
		<-resume
	}
	result := make(chan error, 1)
	go func() {
		status, err := fixture.service.StatusFor(fixture.ctx, fixture.channelID, oldOwner)
		if status != nil {
			result <- errors.New("stale owner received channel status")
			return
		}
		result <- err
	}()
	<-checkedOwner
	replaceExpiredChannel(t, fixture)
	close(resume)
	if err := <-result; ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("stale owner status = %v", err)
	}
}
