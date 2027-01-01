// Package passlife schedules a topic's maintenance passes and fences publication.
package passlife

import (
	"context"
	"sync"
	"time"
)

type Backoff struct {
	First, Cap time.Duration
}

type Snapshot struct {
	Epoch             uint64
	Verified, Running bool
	RetryAt           time.Time
}

// Lifecycle has one runner. Its zero value also accepts dirty marks before startup.
type Lifecycle struct {
	mu    sync.Mutex
	state Snapshot
	wake  chan struct{}
}

func (l *Lifecycle) Snapshot() Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

func (l *Lifecycle) MarkDirty() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state.Epoch++
	l.state.Verified = false
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Publish serializes the final readiness step with dirty marks. The callback
// performs only the final commit, after the pass's source reads have returned.
func (l *Lifecycle) Publish(ctx context.Context, epoch uint64, finish func() error) error {
	return l.commitAtEpoch(ctx, epoch, finish, true)
}

// Commit serializes a pass's final commit with dirty marks without granting readiness.
func (l *Lifecycle) Commit(ctx context.Context, epoch uint64, finish func() error) error {
	return l.commitAtEpoch(ctx, epoch, finish, false)
}

func (l *Lifecycle) commitAtEpoch(ctx context.Context, epoch uint64, finish func() error, verify bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.state.Epoch != epoch {
		return nil
	}
	if err := finish(); err != nil {
		return err
	}
	if verify {
		l.state.Verified = true
		l.state.Running = false
	}
	return nil
}

// Run stays alive until ctx ends. retryBoot backs off before retrying an
// incomplete boot pass. The pass publishes its result using the supplied epoch.
func (l *Lifecycle) Run(ctx context.Context, backoff Backoff, retryBoot bool, pass func(context.Context, uint64) error) {
	if backoff.First <= 0 {
		backoff.First = time.Minute
	}
	if backoff.Cap <= 0 {
		backoff.Cap = time.Hour
	}
	delay := min(backoff.First, backoff.Cap)
	l.mu.Lock()
	l.wake = make(chan struct{}, 1)
	wake := l.wake
	if retryBoot && !l.state.Verified && l.state.Epoch == 0 {
		l.state.RetryAt = time.Now().Add(delay)
		delay += min(delay, backoff.Cap-delay)
	}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.state.Running = false
		l.state.RetryAt = time.Time{}
		l.wake = nil
		l.mu.Unlock()
	}()

	for ctx.Err() == nil {
		l.mu.Lock()
		state := l.state
		if !state.Verified && state.RetryAt.IsZero() {
			l.state.Running = true
		}
		l.mu.Unlock()
		switch {
		case state.Verified:
			select {
			case <-ctx.Done():
			case <-wake:
			}
		case !state.RetryAt.IsZero():
			timer := time.NewTimer(time.Until(state.RetryAt))
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			l.mu.Lock()
			l.state.RetryAt = time.Time{}
			l.mu.Unlock()
		default:
			err := pass(ctx, state.Epoch)
			l.mu.Lock()
			l.state.Running = false
			if err != nil && ctx.Err() == nil {
				l.state.RetryAt = time.Now().Add(delay)
				delay += min(delay, backoff.Cap-delay)
			} else {
				delay = min(backoff.First, backoff.Cap)
			}
			l.mu.Unlock()
		}
	}
}
