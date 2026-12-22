package gossip

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	"golang.org/x/net/websocket"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// preAuthMaxFrameBytes caps the size of a single WebSocket frame this
// transport will accept before its peer has completed BRC-31
// authentication and this node's own allowed_peers/bond checks
// (MarkAuthorized). golang.org/x/net/websocket's own default
// (DefaultMaxPayloadBytes, 32 MiB) otherwise applies from the first frame
// of every connection, authenticated or not — letting an unauthenticated
// sender force up to 32 MiB of read buffer per connection before it has
// proven anything about who it is. The handshake messages that establish
// identity are small (BRC-31 initial request/response, certificates), so
// this never affects a legitimate peer; MarkAuthorized raises the limit
// back to the library default once this connection no longer needs the
// smaller one.
const preAuthMaxFrameBytes = 64 << 10 // 64 KiB

// preAuthHandshakeTimeout is the absolute lifetime of an upgraded connection
// before it completes BRC-31 authentication and local admission. Ten seconds
// matches the established outbound handshake wait and leaves ample time for a
// slow honest peer while bounding silent and trickling clients.
const preAuthHandshakeTimeout = 10 * time.Second

// --- Outbound (client-side) transport ---

// NewWSTransportAdapter dials a WebSocket endpoint and returns a
// ServerWSTransport (which works for both client and server — it's just
// a conn wrapper). This replaces the SDK's WebSocketTransport so we
// own the conn and can close it cleanly.
func NewWSTransportAdapter(endpoint string) (*ServerWSTransport, error) {
	return newWSTransportAdapter(endpoint, 10*time.Second, false)
}

var allowLoopbackExchangeDial atomic.Bool

func newWSTransportAdapter(endpoint string, timeout time.Duration, guardPrivate bool) (*ServerWSTransport, error) {
	return newWSTransportAdapterWithTLS(endpoint, timeout, guardPrivate, nil, "")
}

// newWSTransportAdapterWithTLS is the common dial path. tlsConfig and
// dialAddress stay empty in production; tests use them to trust and reach an
// in-process certificate without calling an ACME directory or DNS.
func newWSTransportAdapterWithTLS(endpoint string, timeout time.Duration, guardPrivate bool, tlsConfig *tls.Config, dialAddress string) (*ServerWSTransport, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	config, err := websocket.NewConfig(endpoint, "http://localhost")
	if err != nil {
		return nil, fmt.Errorf("websocket config %s: %w", endpoint, err)
	}
	config.TlsConfig = tlsConfig
	opts := netguard.Options{DialTimeout: timeout, TLSHandshakeTimeout: timeout, TLSConfig: tlsConfig}
	dialer := netguard.TrustedDialer(opts)
	if guardPrivate && !loopbackExchangeAllowed(config.Location) {
		dialer = netguard.ExchangeDialer(opts)
	}
	dialCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var conn *websocket.Conn
	if dialAddress == "" {
		conn, err = dialer.DialWebsocket(dialCtx, config)
	} else {
		conn, err = dialWebsocketAt(dialCtx, config, netguard.TrustedDialer(opts), dialAddress)
	}
	if err != nil {
		return nil, fmt.Errorf("websocket dial (%s): %w", netguard.ErrorClass(err), err)
	}
	return NewServerWSTransport(conn), nil
}

// loopbackExchangeAllowed is the test switch that lets a peer-exchange dial
// reach a loopback listener.
func loopbackExchangeAllowed(location *url.URL) bool {
	return allowLoopbackExchangeDial.Load() && netguard.IsLoopbackHost(location.Hostname())
}

// dialWebsocketAt preserves config.Location for TLS SNI and the HTTP Host
// while tests connect that name to an in-process loopback listener.
// Production callers leave dialAddress empty and use netguard's WebSocket
// dial.
func dialWebsocketAt(ctx context.Context, config *websocket.Config, dialer *netguard.Dialer, dialAddress string) (*websocket.Conn, error) {
	conn, err := dialer.DialContext(ctx, "tcp", dialAddress)
	if err != nil {
		return nil, err
	}
	connected := false
	defer func() {
		if !connected {
			_ = conn.Close()
		}
	}()
	if config.Location.Scheme == "wss" {
		tlsConfig := config.TlsConfig
		if tlsConfig == nil {
			tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			tlsConfig = tlsConfig.Clone()
		}
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = config.Location.Hostname()
		}
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		conn = tlsConn
	} else if config.Location.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported websocket scheme %q", config.Location.Scheme)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	ws, err := websocket.NewClient(config, conn)
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		return nil, err
	}
	connected = true
	return ws, nil
}

// isUnsafeExchangeIP reports whether ip is an address a peer-exchange
// candidate may never use. The rule lives in netguard (RefusedClass), the
// same one the peer-exchange dialer applies to the address it connects to.
func isUnsafeExchangeIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	_, refused := netguard.RefusedClass(addr)
	return refused
}

// --- Inbound (server-side) transport ---

// ServerWSTransport wraps an already-accepted *websocket.Conn to satisfy
// auth.Transport for inbound mesh peers. The read loop is started by
// StartReceive and runs until the connection closes.
type ServerWSTransport struct {
	conn       *websocket.Conn
	mu         sync.Mutex
	onDataFunc func(context.Context, *auth.AuthMessage) error
	onFrame    func()
	// onDispatchPanic logs a recovered OnData panic (transport_panic.go).
	onDispatchPanic func()
	done            chan struct{} // closed when the connection is lost

	authorized chan struct{} // closed by MarkAuthorized
	authOnce   sync.Once

	writeMu        sync.Mutex
	writeCond      *sync.Cond
	writeQueue     []transportFrame
	queuedBytes    int
	closed         bool
	closeReason    string
	finishOnce     sync.Once
	doneOnce       sync.Once
	writerDone     chan struct{}
	queueMaxFrames int
	queueMaxBytes  int
	queueSoftBytes int
	writeTimeout   time.Duration
	minWriteRate   int
	queueBudget    *transportQueueBudget
}

// NewServerWSTransport wraps an accepted or dialled WebSocket connection,
// capping its per-frame size at preAuthMaxFrameBytes until MarkAuthorized
// is called.
func NewServerWSTransport(conn *websocket.Conn) *ServerWSTransport {
	if conn != nil {
		// net/http's WriteTimeout becomes an absolute connection deadline before
		// a handler hijacks the socket. The mesh owns the connection after the
		// upgrade: its writer installs a fresh bounded deadline for every frame,
		// while this absolute read deadline bounds authentication.
		_ = conn.SetWriteDeadline(time.Time{})
		_ = conn.SetReadDeadline(time.Now().Add(preAuthHandshakeTimeout))
		conn.MaxPayloadBytes = preAuthMaxFrameBytes
	}
	s := &ServerWSTransport{
		conn:           conn,
		done:           make(chan struct{}),
		authorized:     make(chan struct{}),
		writerDone:     make(chan struct{}),
		queueMaxFrames: transportSendQueueFrames,
		queueMaxBytes:  transportSendQueueBytes,
		queueSoftBytes: transportSoftQueueBytes,
		writeTimeout:   transportWriteTimeout,
		minWriteRate:   transportMinWriteRate,
	}
	s.writeCond = sync.NewCond(&s.writeMu)
	if conn == nil {
		s.writeMu.Lock()
		s.markClosedLocked(transportCloseOwner)
		s.writeMu.Unlock()
		close(s.writerDone)
		s.closeDone()
	} else {
		go s.writeLoop()
	}
	return s
}

// Done fires at close, a moment before the read loop exits.
func (s *ServerWSTransport) Done() <-chan struct{} { return s.done }

// MarkAuthorized signals that this connection's remote peer has completed
// BRC-31 authentication and passed this node's own allowed_peers/bond checks.
// It clears the pre-auth read deadline immediately. Its deferred effect —
// raising the per-frame size cap back to the library default — happens inside
// StartReceive's own loop (see there), which is the only code that touches
// conn.MaxPayloadBytes after construction. Idempotent and safe from any
// goroutine.
func (s *ServerWSTransport) MarkAuthorized() {
	s.authOnce.Do(func() {
		if s.conn != nil {
			_ = s.conn.SetReadDeadline(time.Time{})
		}
		close(s.authorized)
	})
}

// Authorized returns a channel that is closed once MarkAuthorized has
// been called for this connection.
func (s *ServerWSTransport) Authorized() <-chan struct{} { return s.authorized }

// raiseFrameLimitIfAuthorized raises the receive cap only from StartReceive's
// goroutine. It reports whether authorization was already observed.
func (s *ServerWSTransport) raiseFrameLimitIfAuthorized() bool {
	select {
	case <-s.authorized:
		s.conn.MaxPayloadBytes = 0
		return true
	default:
		return false
	}
}

func (s *ServerWSTransport) RemoteAddr() string {
	if s.conn == nil {
		return ""
	}
	addr := s.conn.RemoteAddr()
	if addr == nil {
		return ""
	}
	return addr.String()
}

// Close closes the underlying WebSocket connection, causing StartReceive and
// the writer to exit. It is safe to call more than once.
func (s *ServerWSTransport) Close() error {
	return s.closeWithReason(transportCloseOwner)
}

// Send implements auth.Transport.Send.
func (s *ServerWSTransport) Send(_ context.Context, message *auth.AuthMessage) error {
	s.writeMu.Lock()
	if s.closed {
		reason := s.closeReason
		s.writeMu.Unlock()
		return fmt.Errorf("%w: %s", errTransportClosed, reason)
	}
	s.writeMu.Unlock()
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return s.enqueueFrame(data)
}

// OnData implements auth.Transport.OnData.
func (s *ServerWSTransport) OnData(callback func(context.Context, *auth.AuthMessage) error) error {
	s.mu.Lock()
	s.onDataFunc = callback
	s.mu.Unlock()
	return nil
}

func (s *ServerWSTransport) setOnFrame(callback func()) {
	s.mu.Lock()
	s.onFrame = callback
	s.mu.Unlock()
}

// GetRegisteredOnData implements auth.Transport.GetRegisteredOnData.
func (s *ServerWSTransport) GetRegisteredOnData() (func(context.Context, *auth.AuthMessage) error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onDataFunc, nil
}

// StartReceive runs the read loop, dispatching incoming messages to the
// OnData callback. Blocks until the connection closes or errors.
// When the connection is lost, the done channel is closed.
func (s *ServerWSTransport) StartReceive() {
	if s.conn == nil {
		s.closeWithReason(transportCloseOwner)
		return
	}
	defer s.closeDone()
	raised := false
	for {
		if !raised {
			raised = s.raiseFrameLimitIfAuthorized()
		}
		var raw []byte
		if err := websocket.Message.Receive(s.conn, &raw); err != nil {
			// Receive reads the frame header before it checks MaxPayloadBytes.
			// Authorization can therefore close between the check at the top of
			// this loop and that size check. Retry this frame with the raised
			// limit when that happened; the codec retains the frame for the next
			// Receive call, so no bytes are lost or accepted pre-authorization.
			if !raised && errors.Is(err, websocket.ErrFrameTooLarge) && s.raiseFrameLimitIfAuthorized() {
				raised = true
				continue
			}
			s.closeWithReason(transportCloseRemote)
			return // connection closed
		}
		s.mu.Lock()
		onFrame := s.onFrame
		s.mu.Unlock()
		if onFrame != nil {
			onFrame()
		}
		var msg auth.AuthMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		s.mu.Lock()
		fn := s.onDataFunc
		s.mu.Unlock()
		if fn != nil && !s.dispatchAuthMessage(fn, &msg) {
			return // the callback panicked: this connection is closed
		}
	}
}
