package main

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/util"
)

// A peer that answers a dependency under the root's graph id with 404 is asked
// once more under the parent's, and no more: two requests, not three.
func TestGASPDependencyNotFoundUnderTheRootIsRetriedOnceUnderTheParent(t *testing.T) {
	f := newTravFixture(t, 1)
	f.storage.expand[f.parent] = true
	f.remote.notFoundUnder[f.grand] = f.roots[0]
	err, skips := f.run(t, 1)
	if err != nil || skips.mark() != 0 {
		t.Fatalf("page: %v, skipped %d", err, skips.mark())
	}
	if !f.storage.finalized[f.roots[0]] {
		t.Fatal("the root was not admitted through the parent-form retry")
	}
	if got := f.remote.asked[f.grand]; got != 2 {
		t.Fatalf("the dependency was requested %d times, want 2 (root form, then parent form)", got)
	}
}

// A peer that refuses both forms is not asked a third time, and the root is
// skipped.
func TestGASPDependencyRefusedInBothFormsIsAskedTwice(t *testing.T) {
	f := newTravFixture(t, 1)
	f.storage.expand[f.parent] = true
	f.remote.errs[f.grand] = &util.HTTPError{StatusCode: http.StatusNotFound, Err: errors.New("not served")}
	err, skips := f.run(t, 1)
	if err != nil || skips.mark() != 1 {
		t.Fatalf("page: %v, skipped %d, want the root skipped", err, skips.mark())
	}
	if got := f.remote.asked[f.grand]; got != 2 {
		t.Fatalf("the dependency was requested %d times, want 2", got)
	}
}

// A dependency reply that is a different transaction from the one asked for
// refuses the root, and the graph is discarded.
func TestGASPMismatchedDependencyRefusesTheRoot(t *testing.T) {
	f := newTravFixture(t, 1)
	f.remote.swap[f.parent] = f.roots[0]
	err, skips := f.run(t, 1)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if skips.mark() != 1 {
		t.Fatalf("skipped %d, want the root skipped", skips.mark())
	}
	if f.storage.finalized[f.roots[0]] || !f.storage.discarded[f.roots[0]] {
		t.Fatalf("finalized %v, discarded %v", f.storage.finalized, f.storage.discarded)
	}
}

// Whatever graph id a peer puts in a reply, the node is stored under the root.
func TestGASPNodesAreStoredUnderTheRootWhateverThePeerSays(t *testing.T) {
	f := newTravFixture(t, 2)
	bogus := f.parent
	f.remote.graphOverride = &bogus
	err, skips := f.run(t, 1)
	if err != nil || skips.mark() != 0 {
		t.Fatalf("page: %v, skipped %d", err, skips.mark())
	}
	for _, root := range f.roots {
		if got := f.storage.appended[root]; len(got) != 2 {
			t.Fatalf("root %s graph holds %d nodes, want 2", root, len(got))
		}
	}
	if _, stray := f.storage.appended[bogus]; stray {
		t.Fatal("a node was stored under the graph id the peer named")
	}
}

type panickingStorage struct{ *travStorage }

func (panickingStorage) FindNeededInputs(context.Context, *gasp.Node) (*gasp.NodeResponse, error) {
	panic("storage fault")
}

// A graph is discarded on a panic too.
func TestGASPRootDiscardsItsGraphOnAPanic(t *testing.T) {
	f := newTravFixture(t, 1)
	provider := gasp.NewGASP(gasp.Params{Storage: panickingStorage{f.storage}, Remote: f.remote, Unidirectional: true, Topic: "tm_test"})
	defer provider.Close()
	func() {
		defer func() { _ = recover() }()
		_ = processGASPRoot(t.Context(), provider, &f.roots[0])
	}()
	if !f.storage.discarded[f.roots[0]] {
		t.Fatal("the graph was left behind by a panic")
	}
}
