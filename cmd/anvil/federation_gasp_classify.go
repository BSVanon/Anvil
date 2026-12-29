package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"syscall"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	leveldberrors "github.com/syndtr/goleveldb/leveldb/errors"
	leveldbstorage "github.com/syndtr/goleveldb/leveldb/storage"
)

// gaspFailureFailsPage reports whether an item's error says something about
// the peer, the run or this node rather than about the item, so the page must
// not count as served and its cursor must stay.
//
//   - the run's context ending, or a transport failure (reset, EOF, timeout,
//     DNS, a dial that failed), or HTTP 408, 429 or 5xx from the peer: the
//     peer or the run, not the item;
//   - this node's declared-topic storage being full, or a graph proving a
//     block above this node's header tip: this node's state, which a later
//     run may have fixed;
//   - a reply the guard always refuses (too large, malformed, undecodable) or
//     any other HTTP status (a 4xx, 410): the item, which would fail the same
//     way on every run, so holding the cursor for it would stall the pair
//     forever.
func gaspFailureFailsPage(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if isGASPNodeStateFailure(err) {
		return true
	}
	if isGASPItemRefusal(err) {
		return false
	}
	return gaspPeerFailure(err)
}

// gaspPeerFailure reports a failure that is the peer's or the network's:
// HTTP 408, 429 or 5xx, or a transport cause. It is false for the guard's
// per-item refusals, which the *url.Error around them would otherwise make
// look like net errors.
func gaspPeerFailure(err error) bool {
	if isGASPItemRefusal(err) {
		return false
	}
	if status := gaspHTTPStatus(err); status != 0 {
		return status >= http.StatusInternalServerError || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
	}
	var opErr *net.OpError
	var dnsErr *net.DNSError
	var urlErr *url.Error
	var netErr net.Error
	switch {
	case errors.As(err, &opErr), errors.As(err, &dnsErr), errors.As(err, &urlErr):
		return true
	case errors.As(err, &netErr) && netErr.Timeout():
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// isGASPItemRefusal reports a permanent refusal of one item (BRC-76 §6). The http client wraps a RoundTrip error in *url.Error, which is
// a net.Error, so these are matched by sentinel first.
func isGASPItemRefusal(err error) bool {
	return errors.Is(err, netguard.ErrResponseTooLarge) ||
		errors.Is(err, netguard.ErrGASPNodeRefused) ||
		errors.Is(err, netguard.ErrGASPNodeUndecodable) ||
		errors.Is(err, errGASPGraphTooLarge) ||
		errors.Is(err, v3engine.ErrGASPGraphTooCostly) ||
		errors.Is(err, v3engine.ErrTopicMultipleMatches) ||
		errors.Is(err, v3engine.ErrTopicTxBEEFTooLarge) ||
		errors.Is(err, sidecar.ErrAdmissionRequestTooLarge) ||
		errors.Is(err, sidecar.ErrInvalidAdmissionBEEF) ||
		errors.Is(err, v3engine.ErrNetworkRejected) ||
		errors.Is(err, v3engine.ErrNetworkDoubleSpend) ||
		errors.Is(err, v3engine.ErrNetworkStatusUnaccepted)
}

// gaspSkipRecordCap bounds the skipped-item record kept for one pull.
const gaspSkipRecordCap = 64

// gaspSkip is one item a page completed without.
type gaspSkip struct {
	outpoint transaction.Outpoint
	reason   string
}

func gaspPageErrorDetail(err error) string {
	var parsePanic gaspNodeParsingPanic
	if errors.As(err, &parsePanic) {
		return parsePanic.Error()
	}
	switch {
	case errors.Is(err, sidecar.ErrAdmissionRequestTooLarge):
		return sidecar.ErrAdmissionRequestTooLarge.Error()
	case errors.Is(err, sidecar.ErrInvalidAdmissionBEEF):
		return sidecar.ErrInvalidAdmissionBEEF.Error()
	default:
		return netguard.ErrorClass(err)
	}
}

// gaspSkipRecord keeps the last gaspSkipRecordCap skipped items of one
// (peer, topic) pull, in memory, with the reason.
type gaspSkipRecord struct {
	mu    sync.Mutex
	items []gaspSkip
	total int
}

func (r *gaspSkipRecord) add(outpoint transaction.Outpoint, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.items) >= gaspSkipRecordCap {
		r.items = append(r.items[:0], r.items[1:]...)
	}
	r.items = append(r.items, gaspSkip{outpoint: outpoint, reason: gaspPageErrorDetail(err)})
	r.total++
}

// mark returns a position for firstSince: the count of skips so far.
func (r *gaspSkipRecord) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// firstSince returns up to n of the oldest items recorded after mark, so a
// page names its own skips and not an earlier page's.
func (r *gaspSkipRecord) firstSince(mark, n int) []gaspSkip {
	r.mu.Lock()
	defer r.mu.Unlock()
	fresh := min(max(r.total-mark, 0), len(r.items))
	items := r.items[len(r.items)-fresh:]
	return append([]gaspSkip(nil), items[:min(n, len(items))]...)
}

// peerFailureRecorder remembers the first error, of the kind matches accepts,
// that the pinned engine would otherwise swallow. Its processIncomingNode logs
// a dependency's error and returns ErrUnresolvedInputs, so an item whose
// dependency the peer could not serve, or this node could not admit, looks
// like a refused one. This lets the page loop see the failure behind it.
type peerFailureRecorder struct {
	matches func(error) bool

	mu  sync.Mutex
	err error
}

func (r *peerFailureRecorder) note(err error) {
	if err == nil || !r.matches(err) {
		return
	}
	r.noteAlways(err)
}

// noteAlways records err without consulting the matcher.
func (r *peerFailureRecorder) noteAlways(err error) {
	r.mu.Lock()
	if r.err == nil {
		r.err = err
	}
	r.mu.Unlock()
}

// take returns the recorded failure and clears it.
func (r *peerFailureRecorder) take() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.err
	r.err = nil
	return err
}

// gaspPageFailureSource is implemented by a remote or storage that records
// failures seen while serving a page that must hold the cursor.
type gaspPageFailureSource interface {
	TakePeerFailure() error
}

// isGASPNodeStateFailure reports this node's own state refusing the item, so a
// later run may take what this one could not: a full declared-topic store (the
// stored-bytes quota or the declared lookup index's quota), headers behind the
// graph's proof, or a local storage write that failed (disk full or over its
// quota, a read-only or failing disk, a closed or corrupt database).
func isGASPNodeStateFailure(err error) bool {
	if errors.Is(err, v3engine.ErrDeclaredStorageFull) || errors.Is(err, lookup.ErrQuotaExceeded) ||
		errors.Is(err, v3engine.ErrNetworkUnconfirmed) || errors.Is(err, sidecar.ErrFilterUnavailable) ||
		errors.Is(err, v3engine.ErrGASPAnchorAboveHeaderTip) || errors.Is(err, errGASPPageCapacity) {
		return true
	}
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT, syscall.EROFS, syscall.EIO} {
		if errors.Is(err, errno) {
			return true
		}
	}
	// Both corruption types, found through wrapping (leveldberrors.IsCorrupted
	// does not unwrap).
	var corrupted *leveldberrors.ErrCorrupted
	var corruptedFile *leveldbstorage.ErrCorrupted
	return errors.Is(err, leveldb.ErrClosed) || errors.Is(err, leveldb.ErrReadOnly) ||
		errors.As(err, &corrupted) || errors.As(err, &corruptedFile)
}

// nodeStateGASPStorage records, per page, a node-state failure from the
// storage calls that admit a graph (the topic manager runs in FindNeededInputs,
// ValidateGraphAnchor and FinalizeGraph), wherever in the dependency tree it
// happened (see peerFailureRecorder).
type nodeStateGASPStorage struct {
	gasp.Storage
	failures peerFailureRecorder
}

func newNodeStateGASPStorage(inner gasp.Storage) *nodeStateGASPStorage {
	return &nodeStateGASPStorage{Storage: inner, failures: peerFailureRecorder{matches: isGASPNodeStateFailure}}
}

func (s *nodeStateGASPStorage) AppendToGraph(ctx context.Context, node *gasp.Node, spentBy *transaction.Outpoint) error {
	err := s.Storage.AppendToGraph(ctx, node, spentBy)
	s.failures.note(err)
	return err
}

func (s *nodeStateGASPStorage) FindNeededInputs(ctx context.Context, node *gasp.Node) (*gasp.NodeResponse, error) {
	response, err := s.Storage.FindNeededInputs(ctx, node)
	s.failures.note(err)
	return response, err
}

func (s *nodeStateGASPStorage) ValidateGraphAnchor(ctx context.Context, graphID *transaction.Outpoint) error {
	err := s.Storage.ValidateGraphAnchor(ctx, graphID)
	s.failures.note(err)
	return err
}

func (s *nodeStateGASPStorage) FinalizeGraph(ctx context.Context, graphID *transaction.Outpoint) error {
	err := s.Storage.FinalizeGraph(ctx, graphID)
	s.failures.note(err)
	return err
}

// TakePeerFailure returns the first node-state failure since the last call.
func (s *nodeStateGASPStorage) TakePeerFailure() error { return s.failures.take() }
