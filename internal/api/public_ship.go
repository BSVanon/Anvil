package api

import "github.com/BSVanon/Anvil/internal/overlay"

func (s *Server) forEachPublicSHIP(fn func(identity, domain, nodeName, version, topic string) bool) {
	if s.overlayDir == nil {
		return
	}
	s.overlayDir.ForEachSHIPWithPublicationOrigin(func(identity, domain, nodeName, version, topic string, origin overlay.SHIPPublicationOrigin) bool {
		if !s.publicationPolicy.PublicSHIPAllowed(identity, origin.Floor, origin.Retained) {
			return true
		}
		return fn(identity, domain, nodeName, version, topic)
	})
}

func (s *Server) publicSHIPPeers(topic string) ([]*overlay.PeerEntry, error) {
	peers, origins, err := s.overlayDir.LookupSHIPByTopicWithPublicationOrigin(topic)
	if err != nil {
		return nil, err
	}
	visible := peers[:0]
	for index, peer := range peers {
		origin := origins[index]
		if s.publicationPolicy.PublicSHIPAllowed(peer.IdentityPub, origin.Floor, origin.Retained) {
			visible = append(visible, peer)
		}
	}
	return visible, nil
}

// publicSHIPCount is shared by every public aggregate. It counts exactly the
// records that /overlay/lookup could return across all topics.
func (s *Server) publicSHIPCount() int {
	if s.overlayDir == nil {
		return 0
	}
	count := 0
	s.forEachPublicSHIP(func(_, _, _, _, _ string) bool {
		count++
		return true
	})
	return count
}
