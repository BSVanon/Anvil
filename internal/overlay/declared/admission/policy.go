package admission

import (
	"context"
	"errors"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

var (
	ErrTopicMultipleMatches = errors.New("declared topic matched more than one output")
	ErrTopicTxBEEFTooLarge  = errors.New("transaction BEEF exceeds declared topic limit")
	ErrNetworkRejected      = errors.New("network rejected transaction")
	ErrNetworkDoubleSpend   = errors.New("network reported double-spend attempt")
	ErrNetworkUnconfirmed   = errors.New("network acceptance is unconfirmed")
	// ErrNetworkStatusUnaccepted is historical-sync-only: an endpoint answered
	// for the exact txid, but its status was neither accepted nor a named final
	// refusal. The item is skipped; unlike ErrNetworkUnconfirmed, the page is
	// not retried because there was an answer.
	ErrNetworkStatusUnaccepted = errors.New("network status is not accepted")
)

// NetworkCheck is the separate, last-stage policy hook for declarations that
// opt into network_accepted admission.
type NetworkCheck func(context.Context, *transaction.Beef, *chainhash.Hash) error

type networkMemoKey struct{}

type beefCapMemoKey struct{}

type beefCapMemo struct {
	mu      sync.Mutex
	matched map[string]struct{}
}

// WithBEEFCapMemo records matching declared topics across one engine submit so
// storage can check the final, fully merged BEEF before its first output write.
func WithBEEFCapMemo(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, beefCapMemoKey{}, &beefCapMemo{matched: make(map[string]struct{})})
}

func markBEEFCapMatch(ctx context.Context, topic string) {
	memo, _ := ctx.Value(beefCapMemoKey{}).(*beefCapMemo)
	if memo == nil {
		return
	}
	memo.mu.Lock()
	memo.matched[topic] = struct{}{}
	memo.mu.Unlock()
}

// MatchedBEEFCapTopics returns the declared topics that matched during the
// current submit and whether the submit carries Anvil's shared cap memo.
func MatchedBEEFCapTopics(ctx context.Context) ([]string, bool) {
	memo, _ := ctx.Value(beefCapMemoKey{}).(*beefCapMemo)
	if memo == nil {
		return nil, false
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	topics := make([]string, 0, len(memo.matched))
	for topic := range memo.matched {
		topics = append(topics, topic)
	}
	return topics, true
}

type memoResult struct {
	done chan struct{}
	err  error
}

type networkMemo struct {
	mu      sync.Mutex
	results map[chainhash.Hash]*memoResult
}

// WithNetworkCheckMemo gives every topic in one engine submit the same
// txid-bound verdict. A later submit gets a new memo and is judged afresh.
func WithNetworkCheckMemo(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, networkMemoKey{}, &networkMemo{
		results: make(map[chainhash.Hash]*memoResult),
	})
}

func runNetworkCheck(ctx context.Context, txid *chainhash.Hash, check func() error) error {
	memo, _ := ctx.Value(networkMemoKey{}).(*networkMemo)
	if memo == nil || txid == nil {
		return check()
	}
	memo.mu.Lock()
	if result := memo.results[*txid]; result != nil {
		memo.mu.Unlock()
		select {
		case <-result.done:
			return result.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	result := &memoResult{done: make(chan struct{})}
	memo.results[*txid] = result
	memo.mu.Unlock()

	result.err = check()
	close(result.done)
	return result.err
}
