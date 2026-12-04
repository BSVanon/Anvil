package api

import (
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// NotifyEnvelope pushes a mesh-received envelope to all SSE subscribers on its topic.
func (s *Server) NotifyEnvelope(env *envelope.Envelope) {
	s.sseHub.notify(env)
}

// NotifyMessage pushes a local or mesh message to SSE subscribers on its recipient+messageBox.
func (s *Server) NotifyMessage(msg *messaging.StoredMessage) {
	s.msgHub.notifyStored(msg)
	s.pushMessageArrival(msg)
}
