package gossip

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

type connectPeerOptions struct {
	expectedIdentity string
	exchange         bool
	seed             bool
	guardPrivate     bool
	dialTimeout      time.Duration
	tlsConfig        *tls.Config // in-process TLS test seam; production leaves nil
	dialAddress      string      // in-process TLS test seam; production leaves empty
}

// connectPeer is the single outbound connection path. expectedIdentity is
// empty for configured seeds and mandatory for learned peer records.
func (m *Manager) connectPeer(ctx context.Context, endpoint string, opts connectPeerOptions) (*MeshPeer, *ServerWSTransport, string, error) {
	if m.wallet == nil {
		return nil, nil, "", fmt.Errorf("cannot connect to peer: no wallet configured (identity.wif required)")
	}
	transport, err := newWSTransportAdapterWithTLS(endpoint, opts.dialTimeout, opts.guardPrivate, opts.tlsConfig, opts.dialAddress)
	if err != nil {
		return nil, nil, "", fmt.Errorf("websocket transport: %w", err)
	}
	m.attachTransport(transport)
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: m.wallet, Transport: transport})
	connKey, connectionID := m.nextConnection("outbound")
	connectedAt := time.Now()
	mp := &MeshPeer{
		Peer:             peer,
		Endpoint:         endpoint,
		Direction:        "outbound",
		ConnectedAt:      connectedAt,
		origKey:          connKey,
		connectionID:     connectionID,
		closeFunc:        transport.Close,
		transport:        transport,
		exchange:         opts.exchange,
		seed:             opts.seed,
		expectedIdentity: strings.ToLower(opts.expectedIdentity),
	}
	transport.setOnFrame(func() { mp.lastFrameAt.Store(time.Now().UnixNano()) })
	peer.ListenForGeneralMessages(func(callbackCtx context.Context, senderPK *ec.PublicKey, payload []byte) error {
		return m.handlePeerMessage(callbackCtx, mp, transport, senderPK, payload)
	})
	if err := peer.Start(); err != nil {
		_ = transport.Close()
		return nil, nil, "", fmt.Errorf("peer start: %w", err)
	}

	m.mu.Lock()
	mp.lastFrameAt.Store(time.Now().UnixNano())
	m.peers[mp.origKey] = mp
	peerCount := len(m.peers)
	m.mu.Unlock()
	m.recordConnectionEvent(ConnectionEvent{
		Direction: "outbound", Event: "connected", Endpoint: endpoint, PeerCount: peerCount,
		connectionID: connectionID,
	})
	m.logLiveDataReady(peerCount)
	go transport.StartReceive()

	identity, err := m.establishAndAuthorizePeer(ctx, peer, mp, endpoint, 10000)
	if err != nil {
		if !errors.Is(err, errDuplicateConnection) && !errors.Is(err, errSelfConnection) && !errors.Is(err, errPeerRefused) && !errors.Is(err, errIdentityMismatch) && !errors.Is(err, errBondRejected) && !errors.Is(err, errIdentityRemoved) && !errors.Is(err, errConnectionClosed) && !errors.Is(err, errMeshFull) {
			m.removeMeshPeerWithReason(mp, "handshake_failed")
		}
		return mp, transport, identity, fmt.Errorf("peer identity not established: %w", err)
	}
	if !m.hasPeerConnection(mp) {
		return mp, transport, identity, errDuplicateConnection
	}
	transport.MarkAuthorized()
	if err := m.announceInterestsFor(peer, identity); err != nil {
		if !m.hasPeerConnection(mp) {
			return mp, transport, identity, errDuplicateConnection
		}
		m.removeMeshPeerWithReason(mp, "interest_announce_failed")
		return mp, transport, identity, err
	}
	if !m.hasPeerConnection(mp) {
		return mp, transport, identity, errDuplicateConnection
	}
	if m.holdConnectSends(mp, peer, identity) {
		return mp, transport, identity, nil
	}
	m.announceSHIP(peer, identity)
	if !m.hasPeerConnection(mp) {
		return mp, transport, identity, errDuplicateConnection
	}
	m.requestCatchUp(peer, identity)
	return mp, transport, identity, nil
}

// handlePeerMessage gates the first general message for both directions. No
// application message is processed until identity, duplicate, allowlist, and
// bond decisions have completed for this exact socket.
func (m *Manager) handlePeerMessage(ctx context.Context, mp *MeshPeer, transport *ServerWSTransport, senderPK *ec.PublicKey, payload []byte) (err error) {
	defer func() {
		if recover() != nil {
			// One peer's frame must never stop the process or other peers. The
			// line is fixed text: no frame body, no panic value, and the peer
			// only through the address redaction mode.
			//
			// Known limit: the locks are not touched here. A panic while a
			// handler holds presenceMu or m.mu can still stall the node, so a
			// crash becomes a stall, never a silent continue.
			m.logger.With(logaddr.Args("endpoint", mp.Endpoint)...).Warn("mesh peer frame handler panicked; frame dropped and peer closed")
			func() {
				defer func() {
					if recover() != nil {
						m.logger.With(logaddr.Args("endpoint", mp.Endpoint)...).Warn("mesh peer detach after handler panic also panicked")
					}
				}()
				m.removeMeshPeerWithReason(mp, "handler_panic")
			}()
			err = nil
		}
	}()
	return m.handlePeerMessageFrame(ctx, mp, transport, senderPK, payload)
}

func (m *Manager) handlePeerMessageFrame(ctx context.Context, mp *MeshPeer, transport *ServerWSTransport, senderPK *ec.PublicKey, payload []byte) error {
	identity := fmt.Sprintf("%x", senderPK.Compressed())
	mp.admissionMu.Lock()
	if mp.expectedIdentity != "" && identity != mp.expectedIdentity {
		// Only outbound peers carry expectedIdentity (connectPeer sets it;
		// AcceptPeer never does), but the helper keeps this safe if that changes.
		m.logger.Debug("mesh peer identity did not match advertisement",
			append([]any{"expected", truncate(mp.expectedIdentity), "received", truncate(identity)}, peerEndpointLogArgs(mp)...)...)
		m.removeMeshPeerWithReason(mp, "identity_mismatch")
		mp.admissionMu.Unlock()
		return errIdentityMismatch
	}
	m.mu.RLock()
	current := m.peerMappedLocked(mp)
	needsAdmission := current && !mp.admitted
	m.mu.RUnlock()
	if !current {
		mp.admissionMu.Unlock()
		return errDuplicateConnection
	}
	if needsAdmission && !m.allowPeerExact(mp, identity, mp.Direction, mp.Endpoint) {
		mp.admissionMu.Unlock()
		return errPeerRefused
	}
	balance := 0
	if needsAdmission && m.bondChecker != nil && m.bondChecker.Required() {
		var verifyErr error
		balance, verifyErr = m.bondChecker.VerifyBond(senderPK)
		if verifyErr != nil {
			m.logger.With(peerEndpointLogArgs(mp)...).Warn("peer rejected: insufficient bond", "peer", truncate(identity), "error", verifyErr)
			m.removeMeshPeerWithReason(mp, "bond_rejected")
			mp.admissionMu.Unlock()
			return fmt.Errorf("bond required: %w", verifyErr)
		}
	}
	firstIdentity, err := m.bindPeerIdentity(mp, senderPK, true, payload)
	if err != nil {
		mp.admissionMu.Unlock()
		return err
	}
	var admitErr error
	if needsAdmission {
		admitErr = m.admitPeer(mp, balance)
	}
	newlyAdmitted := needsAdmission && admitErr == nil
	mp.admissionMu.Unlock()
	if needsAdmission && !newlyAdmitted {
		return admitErr
	}
	if firstIdentity || newlyAdmitted {
		m.notePeerIdentity(identity)
	}
	if newlyAdmitted && mp.Direction == "inbound" {
		transport.MarkAuthorized()
		if announceErr := m.announceInterestsFor(mp.Peer, identity); announceErr != nil {
			m.logger.Warn("inbound peer interest announce failed", "peer", truncate(identity), "error", announceErr)
		}
		if !m.holdConnectSends(mp, mp.Peer, identity) {
			m.announceSHIP(mp.Peer, identity)
			m.requestCatchUp(mp.Peer, identity)
		}
	}
	return m.handleMessage(identity, senderPK, payload)
}

func (m *Manager) allowPeerExact(mp *MeshPeer, identity, direction, endpoint string) bool {
	if m.allowlist == nil || m.allowlist.allows(identity) {
		return true
	}
	if m.allowlist.shouldLog(identity, time.Now()) {
		m.logger.Warn("peer identity refused: not in [mesh] allowed_peers",
			"peer", truncate(identity), "direction", direction, "endpoint", endpoint)
	}
	m.removeMeshPeerWithReason(mp, "not_allowed")
	return false
}
