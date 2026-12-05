package gossip

import (
	"context"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"
)

type homeCatchUpWorker struct {
	peer     *auth.Peer
	cancel   context.CancelFunc
	done     chan struct{}
	followUp bool // guarded by homeWorkerMu: run one more pass when this one ends
}

// followUpHomeCatchUp starts a catch-up for target, or, when one is already
// running on the same connection, has it run one more pass when it ends, so
// what became owed during the running pass is not skipped.
func (m *Manager) followUpHomeCatchUp(target peerSendTarget) {
	m.homeWorkerMu.Lock()
	if current := m.homeWorkers[target.identity]; current != nil && current.peer == target.peer {
		current.followUp = true
		m.homeWorkerMu.Unlock()
		return
	}
	m.homeWorkerMu.Unlock()
	m.startHomeCatchUp(target)
}

func (m *Manager) startHomeCatchUp(target peerSendTarget) <-chan struct{} {
	if target.peer == nil || target.identity == "" {
		return nil
	}
	for {
		m.mu.Lock()
		peer := m.peers[target.identity]
		currentConnection := peer != nil && admittedPrimaryLocked(target.identity, peer) && peer.Peer == target.peer
		if currentConnection {
			peer.privateHomeCatchUpStarted = true
		}
		m.mu.Unlock()
		if !currentConnection {
			return nil
		}

		m.homeWorkerMu.Lock()
		if m.lifecycleCtx.Err() != nil {
			m.homeWorkerMu.Unlock()
			return nil
		}
		if current := m.homeWorkers[target.identity]; current != nil {
			if current.peer == target.peer {
				m.homeWorkerMu.Unlock()
				return current.done
			}
			current.cancel()
			oldDone := current.done
			m.homeWorkerMu.Unlock()
			select {
			case <-oldDone:
				continue
			case <-m.lifecycleCtx.Done():
				return nil
			}
		}
		ctx, cancel := context.WithCancel(m.lifecycleCtx)
		worker := &homeCatchUpWorker{peer: target.peer, cancel: cancel, done: make(chan struct{})}
		m.homeWorkers[target.identity] = worker
		m.homeWorkerWG.Add(1)
		m.homeWorkerMu.Unlock()

		go func() {
			defer func() {
				cancel()
				m.homeWorkerMu.Lock()
				again := false
				if m.homeWorkers[target.identity] == worker {
					delete(m.homeWorkers, target.identity)
					again = worker.followUp && m.lifecycleCtx.Err() == nil
				}
				close(worker.done)
				m.homeWorkerMu.Unlock()
				if again {
					m.startHomeCatchUp(target) // still counted in homeWorkerWG
				}
				m.homeWorkerWG.Done()
			}()
			pass := m.beginHomeCopyPass()
			completed := m.announcePrivateHomesToTargetContext(ctx, target)
			if completed {
				m.sweepHomeCopyDebt(target.identity, pass)
			}
			if completed && (!m.peerSupportsHomeCopyAck(target.identity) || !m.homeCopyAckForPeer(target.identity)) {
				m.clearHomeOwed(target.identity)
			}
		}()
		return worker.done
	}
}

func (m *Manager) cancelHomeCatchUp(peer *MeshPeer) {
	if peer == nil || peer.Peer == nil {
		return
	}
	m.homeWorkerMu.Lock()
	for _, worker := range m.homeWorkers {
		if worker.peer == peer.Peer {
			worker.cancel()
		}
	}
	m.homeWorkerMu.Unlock()
}

func (m *Manager) cancelAllHomeCatchUp() {
	m.homeWorkerMu.Lock()
	for _, worker := range m.homeWorkers {
		worker.cancel()
	}
	m.homeWorkerMu.Unlock()
}

// ResyncPrivateHomes is idempotent anti-entropy for already-admitted peers.
func (m *Manager) ResyncPrivateHomes() {
	if !m.privateHomesEnabled() {
		return
	}
	targets := m.snapshotAllowedPeers("", nil, false)
	done := make([]<-chan struct{}, 0, len(targets))
	for _, target := range targets {
		if workerDone := m.startHomeCatchUp(target); workerDone != nil {
			done = append(done, workerDone)
		}
	}
	for _, workerDone := range done {
		select {
		case <-workerDone:
		case <-m.lifecycleCtx.Done():
			return
		}
	}
}

func (m *Manager) sendHomeStatus(target peerSendTarget, applied []HomeApplied) error {
	if !m.allowPeerSend(target.identity, sendHomeRecord) {
		return nil
	}
	if len(applied) > 0 {
		kept := applied[:0]
		for _, entry := range applied {
			if m.allowNonEnvelopeItemSend(target.identity, sendHomeRecord, entry.EgressFloor) {
				kept = append(kept, entry)
			}
		}
		applied = kept
		if len(applied) == 0 {
			return nil
		}
	} else if !m.allowNonEnvelopePeerSend(target.identity, sendHomeRecord, envelope.EgressPublicOK) {
		return nil
	}
	payload, err := Encode(MsgHomeStatus, HomeStatusPayload{Version: m.advertisedHomeVersion(), Applied: applied})
	if err != nil {
		return err
	}
	return m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload, target.ctx)
}
