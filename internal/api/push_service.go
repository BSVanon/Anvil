package api

import (
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/push"
)

// Web Push (internal/push): a device of a messagebox owner registers a
// standard PushSubscription and is woken, with a contentless push, when a
// message arrives in the box or the capability queue it registered for. A
// push carries no sender, size, scope or content. Nothing about push crosses
// the mesh.
//
// Routes (owner routes over BRC-31, push_owner.go):
//
//	POST /registerDevice     register or replace a device
//	POST /unregisterDevice   delete a device and its key
//	GET /devices             list the owner's devices

// pushSlot holds what SetPush installs.
type pushSlot struct{ p atomic.Pointer[push.Hub] }

// SetPush installs the web push hub. A nil hub, or a server without a
// messagebox store, turns the device routes off: they answer ERR_PUSH_DISABLED.
// The caller keeps ownership of the hub and closes it after the server stops.
func (s *Server) SetPush(hub *push.Hub) {
	if hub == nil || s.msgStore == nil {
		s.push.p.Store(nil)
		return
	}
	s.push.p.Store(hub)
	s.wirePushQueueHook()
}

func (s *Server) pushHub() *push.Hub { return s.push.p.Load() }

// wirePushQueueHook points the capability queue store's arrival hook at the
// push hub, whichever of the two was installed last.
func (s *Server) wirePushQueueHook() {
	store := s.queueStore()
	if store == nil {
		return
	}
	store.SetArrivalHook(func(queueID, owner string) {
		if hub := s.pushHub(); hub != nil {
			hub.QueueArrival(owner, queueID)
		}
	})
}

// pushMessageArrival is the messagebox store's stored-message hook for web
// push: it hands the hub the recipient and box name only.
func (s *Server) pushMessageArrival(msg *messaging.StoredMessage) {
	if hub := s.pushHub(); hub != nil && msg != nil {
		hub.MessageBoxArrival(strings.ToLower(msg.Recipient), msg.MessageBox)
	}
}

func init() {
	RegisterService(ServiceDef{
		Name: "web_push", Key: "push.enabled", Public: true,
		Summary: "web push: POST /registerDevice with a PushSubscription; a contentless wake-up when a message arrives",
		On:      func(e *FeatureEnv) bool { return e.Srv.pushHub() != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			detail := map[string]any{"register": "POST /registerDevice", "owner_vapid_keys": true}
			if hub := e.Srv.pushHub(); hub != nil {
				detail["vapid_public_key"] = hub.NodePublicKey()
				detail["coalesce_seconds"] = int(hub.Window().Seconds())
			}
			return detail
		},
	})
}
