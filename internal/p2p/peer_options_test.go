package p2p

import (
	"testing"
	"time"
)

func TestConnectionOptionsKeepDefaultsAndAcceptPolicy(t *testing.T) {
	defaults := (Options{}).normalized()
	if defaults.DialTimeout != 10*time.Second || defaults.ReadTimeout != 30*time.Second || defaults.LargeTxReadTimeout != 120*time.Second || defaults.WriteTimeout != 10*time.Second {
		t.Fatalf("defaults = %#v", defaults)
	}
	got := (Options{DialTimeout: time.Second, ReadTimeout: 5 * time.Second, LargeTxReadTimeout: 10 * time.Second, WriteTimeout: time.Second}).normalized()
	if got.DialTimeout != time.Second || got.ReadTimeout != 5*time.Second || got.LargeTxReadTimeout != 10*time.Second || got.WriteTimeout != time.Second {
		t.Fatalf("policy = %#v", got)
	}
}
