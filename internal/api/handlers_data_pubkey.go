package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

const (
	// maxDataPubkeys is the most pubkey values one GET /data may carry.
	maxDataPubkeys = 100
	// dataPubkeyScan bounds how many of a topic's newest public envelopes a
	// pubkey-filtered public read looks through before it applies the limit.
	dataPubkeyScan = 10000
)

// parseDataPubkeys reads the repeatable ?pubkey= filter of GET /data. Each
// value is a compressed secp256k1 key in hex, in either case. It returns nil
// when no filter was given, or a message for a 400 when a value is malformed
// or there are too many.
func parseDataPubkeys(r *http.Request) (map[string]struct{}, string) {
	values := r.URL.Query()["pubkey"]
	if len(values) == 0 {
		return nil, ""
	}
	if len(values) > maxDataPubkeys {
		return nil, fmt.Sprintf("at most %d pubkey values", maxDataPubkeys)
	}
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if messaging.ValidateRecipientKey(value) != nil {
			return nil, "pubkey must be a 66-character compressed public key in hex"
		}
		set[strings.ToLower(value)] = struct{}{}
	}
	return set, ""
}

// filterEnvelopesByPubkey keeps the envelopes signed by one of the keys.
func filterEnvelopesByPubkey(envs []*envelope.Envelope, keys map[string]struct{}) []*envelope.Envelope {
	kept := make([]*envelope.Envelope, 0, len(envs))
	for _, env := range envs {
		if _, ok := keys[strings.ToLower(env.Pubkey)]; ok {
			kept = append(kept, env)
		}
	}
	return kept
}

// scanPublicByPubkey walks a topic's newest public envelopes (at most
// dataPubkeyScan of them) and keeps the first limit signed by one of the keys.
// It filters while it iterates, so memory is bounded by limit, not by the scan.
func (s *Server) scanPublicByPubkey(topic string, limit int, since int64, keys map[string]struct{}) ([]*envelope.Envelope, error) {
	kept := make([]*envelope.Envelope, 0, min(limit, 16))
	err := s.envelopeStore.ScanPublicExactTopic(topic, dataPubkeyScan, since, func(env *envelope.Envelope) bool {
		if topic == heartbeatTopic && !s.publicEnvelopeAllowed(env) {
			return true
		}
		if _, ok := keys[strings.ToLower(env.Pubkey)]; ok {
			kept = append(kept, env)
		}
		return len(kept) < limit
	})
	return kept, err
}
