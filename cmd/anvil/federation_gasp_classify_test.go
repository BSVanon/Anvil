package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/syndtr/goleveldb/leveldb"
	leveldberrors "github.com/syndtr/goleveldb/leveldb/errors"
	leveldbstorage "github.com/syndtr/goleveldb/leveldb/storage"
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// A peer, the network or this node's own state fails the page and holds the
// cursor; a refusal that is about the one item (a 4xx, a validation error, a
// reply the guard always refuses) does not.
func TestGASPFailureFailsPageClassification(t *testing.T) {
	http503 := &util.HTTPError{StatusCode: http.StatusServiceUnavailable, Err: errors.New("server error")}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"503", http503, true},
		{"500 wrapped", fmt.Errorf("error with incoming UTXO: %w", &util.HTTPError{StatusCode: 500}), true},
		{"408", &util.HTTPError{StatusCode: http.StatusRequestTimeout}, true},
		{"429", &util.HTTPError{StatusCode: http.StatusTooManyRequests}, true},
		{"net.OpError reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true},
		{"net.OpError timeout", &net.OpError{Op: "dial", Err: timeoutError{}}, true},
		{"url.Error over OpError", &url.Error{Op: "Post", URL: "http://p", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, true},
		{"url.Error over a refused destination", &url.Error{Op: "Post", URL: "http://p", Err: netguard.ErrRefused}, true},
		{"timeout net.Error", timeoutError{}, true},
		{"unexpected EOF", fmt.Errorf("decode: %w", io.ErrUnexpectedEOF), true},
		{"store full", fmt.Errorf("admission: %w", v3engine.ErrDeclaredStorageFull), true},
		{"network unavailable", fmt.Errorf("admission: %w", v3engine.ErrNetworkUnconfirmed), true},
		{"lookup index quota", fmt.Errorf("admission: %w", lookup.ErrQuotaExceeded), true},
		{"disk full", &os.PathError{Op: "write", Path: "000123.log", Err: syscall.ENOSPC}, true},
		{"disk quota", fmt.Errorf("write: %w", syscall.EDQUOT), true},
		{"read-only disk", fmt.Errorf("write: %w", syscall.EROFS), true},
		{"io error", fmt.Errorf("write: %w", syscall.EIO), true},
		{"database closed", fmt.Errorf("put: %w", leveldb.ErrClosed), true},
		{"database read-only", fmt.Errorf("put: %w", leveldb.ErrReadOnly), true},
		{"database file corrupt", fmt.Errorf("get: %w", &leveldbstorage.ErrCorrupted{Err: errors.New("bad file")}), true},
		{"database corrupt", fmt.Errorf("put: %w", &leveldberrors.ErrCorrupted{Err: errors.New("bad block")}), true},
		{"anchor above tip", fmt.Errorf("anchor: %w", v3engine.ErrGASPAnchorAboveHeaderTip), true},
		{"404", &util.HTTPError{StatusCode: http.StatusNotFound}, false},
		{"400", &util.HTTPError{StatusCode: http.StatusBadRequest}, false},
		{"410", &util.HTTPError{StatusCode: http.StatusGone}, false},
		{"422", &util.HTTPError{StatusCode: http.StatusUnprocessableEntity}, false},
		{"validation error", errors.New("output is not topical"), false},
		{"single match", v3engine.ErrTopicMultipleMatches, false},
		{"BEEF cap", v3engine.ErrTopicTxBEEFTooLarge, false},
		{"network rejected", v3engine.ErrNetworkRejected, false},
		{"network double spend", v3engine.ErrNetworkDoubleSpend, false},
		{"network status not accepted", v3engine.ErrNetworkStatusUnaccepted, false},
		{"guard: too large via url.Error", &url.Error{Op: "Post", URL: "http://p", Err: fmt.Errorf("%w: GASP reply is over 8 bytes", netguard.ErrResponseTooLarge)}, false},
		{"guard: refused reply via url.Error", &url.Error{Op: "Post", URL: "http://p", Err: fmt.Errorf("%w: bad", netguard.ErrGASPNodeRefused)}, false},
		{"guard: undecodable reply via url.Error", &url.Error{Op: "Post", URL: "http://p", Err: fmt.Errorf("%w: eof", netguard.ErrGASPNodeUndecodable)}, false},
		{"guard: too large from a body read", fmt.Errorf("read: %w", netguard.ErrResponseTooLarge), false},
	}
	for _, tc := range cases {
		if got := gaspFailureFailsPage(context.Background(), tc.err); got != tc.want {
			t.Errorf("%s: fails page = %v, want %v", tc.name, got, tc.want)
		}
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if !gaspFailureFailsPage(done, errors.New("anything")) {
		t.Error("an ended run context must fail the page")
	}
}

// pageClient wraps the in-process peer and answers node requests by a rule.
type pageClient struct {
	*gaspPeerClient
	// node returns a non-nil error to fail the node request, given the graph
	// root txid and the requested txid.
	node func(graph, requested string) (*http.Response, error)
}

func (c *pageClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/requestForeignGASPNode" && c.node != nil {
		body, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(body))
		var wire struct {
			GraphID *transaction.Outpoint `json:"graphID"`
			Txid    string                `json:"txid"`
		}
		if json.Unmarshal(body, &wire) == nil && wire.GraphID != nil {
			if response, err := c.node(wire.GraphID.Txid.String(), wire.Txid); response != nil || err != nil {
				if response != nil {
					response.Request = request
				}
				return response, err
			}
		}
	}
	return c.gaspPeerClient.Do(request)
}

func statusResponse(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader([]byte(`{"error":"fixed"}`)))}
}

// pullOnce runs one standard sync against a served spend and returns the
// target's cursor and whether it holds the output.
func pullOnce(t *testing.T, target *engine.Engine, targetStore *anvilstorage.Storage, client util.HTTPClient, spend transaction.Outpoint, backoff *peerhygiene.SyncBackoff) (cursor float64, admitted bool) {
	t.Helper()
	_ = syncStandardPeersOnce(t.Context(), target, client, slog.Default(), nil, backoff)
	cursor, err := targetStore.GetLastInteraction(t.Context(), standardSyncPeer, memberSyncTestTopic)
	if err != nil {
		t.Fatal(err)
	}
	return cursor, held(t, targetStore, spend)
}

// The pinned engine logs a dependency's fetch error and returns "unresolved
// inputs" for the item, which reads as a refused item. A dependency the peer
// could not serve right now (503) must hold the cursor; one it does not have
// (404) is the item's.
func TestStandardGASPPageHoldsCursorWhenADependencyFetchFails(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      func() (*http.Response, error)
		wantCursor bool
		wantBackup bool
	}{
		{"503 from the peer", func() (*http.Response, error) { return statusResponse(http.StatusServiceUnavailable), nil }, false, true},
		{"transport error", func() (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: standardSyncPeer, Err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}}
		}, false, true},
		{"404 for the dependency", func() (*http.Response, error) { return statusResponse(http.StatusNotFound), nil }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sourceStore := newMemberSyncEngine(t, false)
			spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
			target, targetStore := newStandardSyncTarget(t)
			client := &pageClient{gaspPeerClient: &gaspPeerClient{handler: canonicalGASPMux(source)}, node: func(graph, requested string) (*http.Response, error) {
				if graph == requested {
					return nil, nil
				}
				return tc.reply()
			}}
			backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
			cursor, admitted := pullOnce(t, target, targetStore, client, spend, backoff)
			if admitted {
				t.Fatal("an output with an unfetched dependency was admitted")
			}
			if (cursor > 0) != tc.wantCursor {
				t.Fatalf("cursor = %v, advanced = %v, want %v", cursor, cursor > 0, tc.wantCursor)
			}
			if backoff.Allow(standardSyncPeer, memberSyncTestTopic) == tc.wantBackup {
				t.Fatalf("backing off = %v, want %v", !backoff.Allow(standardSyncPeer, memberSyncTestTopic), tc.wantBackup)
			}
		})
	}
}

// A reply the guard always refuses fails the same on every run, so it must
// not pin the cursor; the same *url.Error around a transport cause must.
func TestStandardGASPGuardRefusalAdvancesAndTransportHolds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cause      error
		wantCursor bool
	}{
		{"too large", fmt.Errorf("%w: GASP reply is over 8 bytes", netguard.ErrResponseTooLarge), true},
		{"refused reply", fmt.Errorf("%w: bad script", netguard.ErrGASPNodeRefused), true},
		{"undecodable reply", fmt.Errorf("%w: eof", netguard.ErrGASPNodeUndecodable), true},
		{"connection reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sourceStore := newMemberSyncEngine(t, false)
			spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
			target, targetStore := newStandardSyncTarget(t)
			client := &pageClient{gaspPeerClient: &gaspPeerClient{handler: canonicalGASPMux(source)}, node: func(string, string) (*http.Response, error) {
				return nil, &url.Error{Op: "Post", URL: standardSyncPeer + "/requestForeignGASPNode", Err: tc.cause}
			}}
			cursor, admitted := pullOnce(t, target, targetStore, client, spend, peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour))
			if admitted || (cursor > 0) != tc.wantCursor {
				t.Fatalf("admitted = %v, cursor = %v; want not admitted and cursor advanced = %v", admitted, cursor, tc.wantCursor)
			}
		})
	}
}

// A topic at its stored-bytes quota is this node's state: the page holds its
// cursor so the items are still pulled once there is room.
func TestStandardGASPPageHoldsCursorWhenStoreFull(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, quotaFullManager{})
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	cursor, admitted := pullOnce(t, target, targetStore, &gaspPeerClient{handler: canonicalGASPMux(source)}, spend, backoff)
	if admitted || cursor != 0 {
		t.Fatalf("admitted = %v, cursor = %v; want neither with the store full", admitted, cursor)
	}
}

// failingAdmissionManager refuses every admission with err.
type failingAdmissionManager struct {
	memberSyncTestManager
	err error
}

func (m failingAdmissionManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{}, m.err
}

// The declared lookup index's quota and a local storage write that failed are
// this node's state too: the cursor holds, so the items are pulled again once
// the node has room, instead of being refused for good.
func TestStandardGASPPageHoldsCursorOnLookupQuotaAndStorageWriteFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"lookup index quota", fmt.Errorf("admission refused: %w", lookup.ErrQuotaExceeded)},
		{"disk full", &os.PathError{Op: "write", Path: "000123.log", Err: syscall.ENOSPC}},
		{"database closed", fmt.Errorf("put: %w", leveldb.ErrClosed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sourceStore := newMemberSyncEngine(t, false)
			spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
			target, targetStore := newStandardSyncTarget(t)
			target.RegisterTopicManager(memberSyncTestTopic, failingAdmissionManager{err: tc.err})
			cursor, admitted := pullOnce(t, target, targetStore, &gaspPeerClient{handler: canonicalGASPMux(source)}, spend, peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour))
			if admitted || cursor != 0 {
				t.Fatalf("admitted = %v, cursor = %v; want neither", admitted, cursor)
			}
		})
	}
}

// newBehindTarget is a standard-path target whose header store has not seen
// the block that proves the funding output.
func newBehindTarget(t *testing.T) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	root := t.TempDir()
	directory, err := anviloverlay.NewDirectory(filepath.Join(root, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	store := anvilstorage.New(directory.DB())
	if err := store.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	target := engine.NewEngine(&engine.Config{
		Storage: store, ChainTracker: headerStore, HostingURL: "https://node.invalid",
		Managers: map[string]engine.TopicManager{memberSyncTestTopic: memberSyncTestManager{}},
	})
	target.SyncConfiguration = map[string]engine.SyncConfiguration{
		memberSyncTestTopic: {Type: engine.SyncConfigurationPeers, Peers: []string{standardSyncPeer}, Concurrency: 1},
	}
	return target, store
}

// A graph that proves a block this node's headers have not reached cannot be
// checked yet. That is this node being behind, not the graph being bad, so
// the page holds its cursor. The target here goes through the production
// storage wrapper (v3engine.NewGASPStorage), which names the cause.
func TestStandardGASPPageHoldsCursorWhenHeadersAreBehind(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newBehindTarget(t)
	cursor, admitted := pullOnce(t, target, targetStore, &gaspPeerClient{handler: canonicalGASPMux(source)}, spend, peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour))
	if admitted || cursor != 0 {
		t.Fatalf("admitted = %v, cursor = %v; want neither with headers behind", admitted, cursor)
	}
}
