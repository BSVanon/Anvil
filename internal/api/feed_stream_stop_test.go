package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// stopAfterFirstWrite closes the stream's stop signal once one frame is out.
type stopAfterFirstWrite struct {
	*httptest.ResponseRecorder
	stop   chan struct{}
	writes int
}

func (w *stopAfterFirstWrite) Write(p []byte) (int, error) {
	return w.WriteString(string(p))
}

func (w *stopAfterFirstWrite) WriteString(s string) (int, error) {
	w.writes++
	if w.writes == 1 {
		close(w.stop)
	}
	return w.ResponseRecorder.WriteString(s)
}

// The stop signal is checked between the writes of one page, so a revoke ends
// a slow reader's stream before the rest of the page is sent.
func TestFeedStreamStopsBetweenWritesOfOnePage(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	for _, body := range []string{"page-one", "page-two", "page-three"} {
		f.post(t, owner, id, body)
	}
	w := &stopAfterFirstWrite{ResponseRecorder: httptest.NewRecorder(), stop: make(chan struct{})}
	var rw http.ResponseWriter = w
	st := &liveFeedStream{w: rw, store: f.store, id: id, secret: secret, ctx: context.Background(), stopped: w.stop}
	if st.sendBacklog() {
		t.Fatal("sendBacklog reported the stream goes on after the stop signal")
	}
	body := w.Body.String()
	if !strings.Contains(body, "page-one") {
		t.Fatalf("the first post was not sent: %q", body)
	}
	if strings.Contains(body, "page-two") || strings.Contains(body, "page-three") {
		t.Fatalf("posts were written after the stop signal: %q", body)
	}
}
