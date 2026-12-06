package api

import (
	"errors"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// Capability queues (internal/capbox): a box an owner creates on this node
// that anyone holding its secret can send to without logging in. A send lands
// in the owner's messagebox here, so list, acknowledge, SSE and TTL apply as
// for any message. Sends are never gossiped; they are copied only to the
// owner's other named homes.
//
// Routes:
//
//	POST /q/{id}            public; capability secret or paid quote (queue_send.go)
//	POST /q/{id}/quote      public; one-use paid queue quote (queue_toll.go)
//	POST /queues/*          owner routes over BRC-31 (queue_owner.go)
//	/admin/boxes*           operator suspend, resume and list (queue_admin.go)

// queueSlot holds what SetQueues installs.
type queueSlot struct{ p atomic.Pointer[capbox.Store] }

var (
	queueSendsAccepted = counters.Register(counters.Spec{
		Name: "queue_sends_accepted", Public: true,
		Help: "capability queue sends stored for a queue owner",
	})
	queueSendsRefused = counters.Register(counters.Spec{
		Name: "queue_sends_refused",
		Help: "capability queue sends refused for any reason (operator only)",
	})
)

// SetQueues installs the capability queue store. A nil store, or a server
// without a messagebox store, turns the queue routes off: they answer
// ERR_QUEUES_DISABLED. The caller keeps ownership of the store and closes it
// after the server stops.
func (s *Server) SetQueues(store *capbox.Store) {
	if store == nil || s.msgStore == nil {
		s.queues.p.Store(nil)
		return
	}
	store.SetSink(messageboxSink{store: s.msgStore, origin: s.identityPub})
	s.queues.p.Store(store)
	s.wirePushQueueHook()
}

func (s *Server) queueStore() *capbox.Store { return s.queues.p.Load() }

// messageboxSink lands queue sends in the owner's messagebox through the
// messagebox store's own insert API, with a node-made message ID.
type messageboxSink struct {
	store  *messaging.Store
	origin string
}

func (m messageboxSink) Deliver(recipient, messageBox, sender string, body []byte, toll *capbox.TollReceipt) (string, error) {
	var receipt *messaging.TollReceipt
	if toll != nil {
		converted := messaging.TollReceipt(*toll)
		receipt = &converted
	}
	id, err := m.store.SendWithToll(&messaging.Message{
		Sender: sender, Recipient: recipient, MessageBox: messageBox, Body: string(body),
	}, m.origin, receipt)
	if errors.Is(err, messaging.ErrPairQuota) || errors.Is(err, messaging.ErrInboxQuota) || errors.Is(err, messaging.ErrStoreFull) {
		return "", capbox.ErrSinkFull
	}
	return id, err
}

func (m messageboxSink) Usage(sender, recipient string) (int64, int64, error) {
	return m.store.PairUsage(sender, recipient)
}

func init() {
	RegisterService(ServiceDef{
		Name: "queues", Key: "capbox.enabled", Public: true,
		Summary: "capability and paid queues: POST /q/{id}, no sender login",
		On:      func(e *FeatureEnv) bool { return e.Srv.queueStore() != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			detail := map[string]any{
				"access": "POST /q/{id}", "quote_access": "POST /q/{id}/quote",
				"modes": []string{capbox.ModeCapability, capbox.ModePaid}, "max_body_bytes": capbox.MaxBodyBytes,
			}
			if store := e.Srv.queueStore(); store != nil {
				detail["toll_quote_ttl_seconds"] = int(store.Options().TollQuoteTTL.Seconds())
			}
			if e.Srv.messageboxBRC31 {
				detail["owner_routes"] = "brc31"
			}
			if e.Srv.feedStore() != nil {
				detail["feeds"] = true
				detail["feed_access"] = "GET /f/{id}"
			}
			return detail
		},
	})
}
