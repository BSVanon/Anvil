package admission

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"
)

type deadlineSignatureVerifier struct {
	entered chan struct{}
}

func (v *deadlineSignatureVerifier) VerifySignature(ctx context.Context, _ wallet.VerifySignatureArgs, _ string) (*wallet.VerifySignatureResult, error) {
	close(v.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (*deadlineSignatureVerifier) GetPublicKey(context.Context, wallet.GetPublicKeyArgs, string) (*wallet.GetPublicKeyResult, error) {
	panic("GetPublicKey must not follow a canceled signature check")
}

func TestSignatureCheckDeadlineKeepsContextCause(t *testing.T) {
	fixture := loadTypeScriptFixtures(t)[0]
	manager := NewTopicManager(minimalDeclaration(typescriptFixtureRule(t, fixture)))
	verifier := &deadlineSignatureVerifier{entered: make(chan struct{})}
	manager.verifier = verifier
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, _, err := manager.Extract(ctx, transactionWithScripts(fixtureScript(t, fixture)), 0)
	select {
	case <-verifier.entered:
	default:
		t.Fatal("signature verification was not entered before the deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errCanceled) {
		t.Fatalf("signature deadline error = %v, want deadline and declared cancellation sentinel", err)
	}
}
