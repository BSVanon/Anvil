package gossip

import (
	"sync"
	"testing"
)

func TestMessagingPolicyInstallConcurrentWithReaders(t *testing.T) {
	manager := NewManager(ManagerConfig{AllowedPeers: []string{"allowed"}})
	start := make(chan struct{})
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for range 1000 {
				_ = manager.privateHomesEnabled()
				_ = manager.homeResolverOrDefault()
				_ = manager.peerAllowedForForward("allowed")
			}
		}()
	}

	close(start)
	for range 1000 {
		manager.SetMessagingPolicy(MessagingPolicy{
			ForwardPeers: NewForwardPeerFilter([]string{"allowed"}),
		})
		manager.SetMessagingPolicy(MessagingPolicy{})
	}
	readers.Wait()
}
