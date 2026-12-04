package api

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// feedRig is a queue rig with the feed kind on.
type feedRig struct {
	*queueRig
}

func newFeedRig(t *testing.T, fo capbox.FeedOptions) *feedRig {
	t.Helper()
	return newFeedRigWith(t, fo, nil)
}

func newFeedRigWith(t *testing.T, fo capbox.FeedOptions, mutate func(*Server)) *feedRig {
	t.Helper()
	q := newQueueRig(t, capbox.Options{}, mutate)
	q.store.SetFeeds(fo)
	return &feedRig{q}
}

// createFeed makes a feed over the BRC-31 owner route.
func (f *feedRig) createFeed(t *testing.T, owner sdkwallet.Interface, opts map[string]any) string {
	t.Helper()
	if opts == nil {
		opts = map[string]any{}
	}
	out, code := authPost(t, owner, f.ts.URL+"/feeds/create", opts)
	if code != http.StatusOK || out["status"] != "success" {
		t.Fatalf("create feed = %d %v", code, out)
	}
	feed, _ := out["feed"].(map[string]any)
	id, _ := feed["id"].(string)
	if id == "" || feed["kind"] != "feed" {
		t.Fatalf("create feed answer = %v", out)
	}
	return id
}

// issue returns a member ID and read secret.
func (f *feedRig) issue(t *testing.T, owner sdkwallet.Interface, feed string) (string, string) {
	t.Helper()
	out, code := authPost(t, owner, f.ts.URL+"/feeds/issue", map[string]any{"id": feed})
	member, _ := out["member_id"].(string)
	secret, _ := out["secret"].(string)
	if code != http.StatusOK || member == "" || secret == "" {
		t.Fatalf("issue = %d %v", code, out)
	}
	return member, secret
}

func (f *feedRig) post(t *testing.T, owner sdkwallet.Interface, feed, body string) string {
	t.Helper()
	out, code := authPost(t, owner, f.ts.URL+"/feeds/post", map[string]any{"id": feed, "ciphertext": body})
	post, _ := out["post"].(map[string]any)
	id, _ := post["id"].(string)
	if code != http.StatusOK || id == "" {
		t.Fatalf("post = %d %v", code, out)
	}
	return id
}

// read GETs /f/{id} as a member. Query is the raw query string without "?".
func (f *feedRig) read(t *testing.T, feed, secret, query string) queueAnswer {
	t.Helper()
	url := f.ts.URL + "/f/" + feed
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set(queueSecretHeader, secret)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	resp.Header.Del("Date")
	return queueAnswer{code: resp.StatusCode, body: raw, header: resp.Header}
}

// feedStream is an open SSE read. Frames holds each data frame's text as it
// arrives; Closed is closed when the server ends the stream.
type feedStream struct {
	resp   *http.Response
	lines  chan string
	Closed chan struct{}
	cancel context.CancelFunc
}

func (f *feedRig) stream(t *testing.T, feed, secret string, header map[string]string) *feedStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.ts.URL+"/f/"+feed, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(queueSecretHeader, secret)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s := &feedStream{resp: resp, lines: make(chan string, 256), Closed: make(chan struct{}), cancel: cancel}
	t.Cleanup(func() { cancel(); resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		cancel()
		t.Fatalf("stream = %d %s", resp.StatusCode, raw)
	}
	go func() {
		defer close(s.Closed)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
	}()
	return s
}

// next returns the next line that has the prefix, within wait.
func (s *feedStream) next(t *testing.T, prefix string, wait time.Duration) string {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case line := <-s.lines:
			if strings.HasPrefix(line, prefix) {
				return line
			}
		case <-deadline:
			t.Fatalf("no %q line within %s", prefix, wait)
		case <-s.Closed:
			select {
			case line := <-s.lines:
				if strings.HasPrefix(line, prefix) {
					return line
				}
				continue
			default:
			}
			t.Fatalf("stream closed before a %q line", prefix)
		}
	}
}

// closesWithin reports whether the server ends the stream within wait.
func (s *feedStream) closesWithin(wait time.Duration) bool {
	select {
	case <-s.Closed:
		return true
	case <-time.After(wait):
		return false
	}
}

// newFastFeedRig is a feed rig whose streams re-check and ping quickly.
func newFastFeedRig(t *testing.T, fo capbox.FeedOptions) *feedRig {
	t.Helper()
	old := feedStreamRecheck
	feedStreamRecheck = 25 * time.Millisecond
	t.Cleanup(func() { feedStreamRecheck = old })
	return newFeedRigWith(t, fo, func(s *Server) { s.sseHeartbeat = 50 * time.Millisecond })
}
