package txrelay

import (
	"context"
	"testing"
	"time"
)

func TestBroadcasterOptionsReachClient(t *testing.T) {
	c := NewARCClientFromBroadcastersWithOptions([]BroadcasterEndpoint{{Kind: BroadcasterARC, URL: "https://example.invalid"}}, Options{RequestTimeout: time.Second, WalkTimeout: 5 * time.Second, Cooldown: 0, CooldownSet: true})
	if c.client.Timeout != time.Second || c.opts.WalkTimeout != 5*time.Second || c.opts.Cooldown != 0 {
		t.Fatalf("options = %#v, timeout=%s", c.opts, c.client.Timeout)
	}
}

func TestAttemptBudgetUsesConfiguredRequestTimeout(t *testing.T) {
	endpoints := []BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: "https://one.invalid"},
		{Kind: BroadcasterARC, URL: "https://two.invalid"},
		{Kind: BroadcasterWhatsOnChain, URL: "https://three.invalid"},
	}
	c := NewARCClientFromBroadcastersWithOptions(endpoints, Options{
		RequestTimeout: 2 * time.Minute,
		WalkTimeout:    3 * time.Minute,
	})
	walk, cancelWalk := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancelWalk()
	attempt, cancelAttempt := c.attemptContext(walk, []int{0, 1, 2}, 0)
	defer cancelAttempt()
	deadline, ok := attempt.Deadline()
	if !ok || time.Until(deadline) <= 30*time.Second {
		t.Fatalf("first attempt budget = %v, want over 30s", time.Until(deadline))
	}
}

func TestDefaultAttemptBudgetMatchesHistoricLimit(t *testing.T) {
	endpoints := []BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: "https://one.invalid"},
		{Kind: BroadcasterARC, URL: "https://two.invalid"},
		{Kind: BroadcasterWhatsOnChain, URL: "https://three.invalid"},
	}
	c := NewARCClientFromBroadcasters(endpoints)
	walk, cancelWalk := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancelWalk()
	attempt, cancelAttempt := c.attemptContext(walk, []int{0, 1, 2}, 0)
	defer cancelAttempt()
	deadline, ok := attempt.Deadline()
	budget := time.Until(deadline)
	if !ok || budget < 29*time.Second || budget > 30*time.Second {
		t.Fatalf("default first attempt budget = %v, want historic 30s", budget)
	}
}
