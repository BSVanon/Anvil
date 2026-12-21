package envelope

import "github.com/BSVanon/Anvil/internal/sidecar"

type heartbeatServices struct {
	ads     []sidecar.Advertisement
	present bool
}

func (e *Envelope) readHeartbeatServices() heartbeatServices {
	if e.heartbeat != nil {
		return *e.heartbeat
	}
	ads, present := sidecar.AdvertisementsFromHeartbeat(e.Payload)
	return heartbeatServices{ads: ads, present: present}
}

func (e *Envelope) HeartbeatAdvertisements() []sidecar.Advertisement {
	return e.readHeartbeatServices().ads
}

func (e *Envelope) HeartbeatHasServices() bool {
	return e.readHeartbeatServices().present
}
