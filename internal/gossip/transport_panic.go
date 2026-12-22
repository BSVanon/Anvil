package gossip

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/auth"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

const transportCloseHandlerPanic = "handler_panic"

// setOnDispatchPanic registers the line logged when the OnData callback panics
// on a frame from this connection.
func (s *ServerWSTransport) setOnDispatchPanic(callback func()) {
	s.mu.Lock()
	s.onDispatchPanic = callback
	s.mu.Unlock()
}

// dispatchAuthMessage runs the OnData callback under a recover. Handshake
// frames reach the go-sdk peer here before the sender is authenticated, outside
// the per-peer message recover. A panic closes only this connection and
// reports false; the process and other connections carry on.
func (s *ServerWSTransport) dispatchAuthMessage(fn func(context.Context, *auth.AuthMessage) error, msg *auth.AuthMessage) (ok bool) {
	defer func() {
		if recover() == nil {
			return
		}
		ok = false
		s.mu.Lock()
		report := s.onDispatchPanic
		s.mu.Unlock()
		if report != nil {
			func() {
				defer func() { _ = recover() }()
				report()
			}()
		}
		_ = s.closeWithReason(transportCloseHandlerPanic)
	}()
	_ = fn(context.Background(), msg)
	return true
}

// logTransportDispatchPanic is the one fixed line for a recovered handshake
// dispatch panic: no frame contents, the address only through logaddr.
func (m *Manager) logTransportDispatchPanic(transport *ServerWSTransport) {
	m.logger.With(logaddr.Args("endpoint", transport.RemoteAddr())...).Warn("mesh auth frame handler panicked; connection closed")
}
