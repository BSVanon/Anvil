package messaging

import (
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/envelope"
)

func encodeRecord(record *StoredMessage) ([]byte, error) {
	return json.Marshal(diskRecord{
		Message: record.Message, AttestedBy: record.AttestedBy, Toll: record.Toll,
		ReceivedAt: record.ReceivedAt, ExpiryBase: record.ExpiryBase, EgressFloor: record.EgressFloor,
	})
}

func decodeRecord(data []byte) (*StoredMessage, error) {
	var record diskRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	floor := record.EgressFloor
	if floor != envelope.EgressPublicOK {
		floor = envelope.EgressMembersOnly
	}
	return &StoredMessage{
		Message: record.Message, AttestedBy: record.AttestedBy, Toll: record.Toll,
		ReceivedAt: record.ReceivedAt, ExpiryBase: record.ExpiryBase, EgressFloor: floor,
	}, nil
}

func deliveredFloor(floors []envelope.EgressFloor) envelope.EgressFloor {
	if len(floors) == 0 || floors[0] == envelope.EgressPublicOK {
		return envelope.EgressPublicOK
	}
	return envelope.EgressMembersOnly
}

// countDelivered counts one newly stored message. A message whose egress
// floor is not public came through a closed mesh or a private peer class, so
// it counts into the operator-only twin and never into the public family.
func countDelivered(record *StoredMessage) {
	if record.EgressFloor == envelope.EgressPublicOK {
		counters.Delivered.Inc()
		return
	}
	counters.DeliveredPrivate.Inc()
}
