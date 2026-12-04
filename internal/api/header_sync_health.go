package api

import (
	"bytes"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/libsv/go-p2p/wire"
)

func (s *Server) headersInSync() bool {
	if s.headerStore == nil || s.headerSyncStatus == nil {
		return false
	}
	tip := s.headerStore.Tip()
	raw, err := s.headerStore.HeaderAtHeight(tip)
	if err != nil {
		return false
	}
	var header wire.BlockHeader
	if header.Deserialize(bytes.NewReader(raw)) != nil {
		return false
	}
	sync := s.headerSyncStatus()
	last, err := time.Parse(time.RFC3339, sync.LastSuccessAt)
	if err != nil {
		return false
	}
	return goodneighbour.HeadersHealthy(last, sync.LastTip == tip, header.Timestamp, time.Now(), 30*time.Minute)
}
