package api

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

const scopedStreamPath = "/data/subscribe?topic=sample:private-stream"

func openScopedTestStream(t *testing.T, f *scopedFixture, caller scopedCaller) *http.Response {
	t.Helper()
	r := f.request(t, http.MethodGet, scopedStreamPath, nil)
	f.sign(r, caller, nil, time.Now())
	response, err := f.client.Do(r)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

func TestScopedStreamRevocationKeepsOtherEntryActive(t *testing.T) {
	for _, change := range []string{"scope removed", "entry removed", "secret rotated"} {
		t.Run(change, func(t *testing.T) {
			srv := testServer(t)
			t.Cleanup(srv.Close)
			f := newScopedFixture(t, srv, 0)
			first := f.add(t, "retiring", []string{sidecar.ScopePrivateRead}, nil)
			other := f.add(t, "staying", []string{sidecar.ScopePrivateRead}, nil)
			ctx, cancel := context.WithCancel(t.Context())
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				f.Run(ctx)
			}()
			t.Cleanup(func() { cancel(); <-stopped })

			const openAudit = `method=GET route="GET /data/subscribe" status=200 stream=open`
			retiring := openScopedTestStream(t, f, first)
			require.Equal(t, http.StatusOK, retiring.StatusCode)
			require.Equal(t, 1, strings.Count(f.logs.String(), openAudit))
			staying := openScopedTestStream(t, f, other)
			require.Equal(t, http.StatusOK, staying.StatusCode)
			require.Equal(t, 2, strings.Count(f.logs.String(), openAudit))
			require.NotContains(t, f.logs.String(), "stream=end")

			switch change {
			case "secret rotated":
				_, err := sidecar.NewSecrets(f.dir).Rotate(first.entry.Name)
				require.NoError(t, err)
			case "scope removed":
				editSidecarStateFile(t, f.dir, first.entry.Name, "scopes", "")
			default:
				editSidecarStateFile(t, f.dir, first.entry.Name, "", "")
			}

			ended := make(chan error, 1)
			go func() {
				_, err := io.ReadAll(retiring.Body)
				ended <- err
			}()
			select {
			case err := <-ended:
				require.NoError(t, err)
			case <-time.After(2500 * time.Millisecond):
				t.Fatal("retired stream did not end on the registry tick")
			}
			logs := f.logs.String()
			require.Equal(t, 1, strings.Count(logs, `method=GET route="GET /data/subscribe" status=200 stream=end`))
			require.NotContains(t, logs, "sidecar=retiring")
			require.NotContains(t, logs, "sidecar=staying")
			srv.sseHub.notify(&envelope.Envelope{Topic: "sample:private-stream", Private: true, Payload: "still-private"})
			reader := bufio.NewReader(staying.Body)
			id, err := reader.ReadString('\n')
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(id, "id: "), id)
			data, err := reader.ReadString('\n')
			require.NoError(t, err)
			require.Contains(t, data, "still-private")
		})
	}
}

func TestScopedStreamCap(t *testing.T) {
	srv := testServer(t)
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	reader := f.add(t, "reader", []string{sidecar.ScopePrivateRead}, nil)
	other := f.add(t, "other", []string{sidecar.ScopePrivateRead}, nil)
	for range 8 {
		require.Equal(t, http.StatusOK, openScopedTestStream(t, f, reader).StatusCode)
	}
	excess := f.call(t, reader, http.MethodGet, scopedStreamPath, nil)
	require.Equal(t, http.StatusTooManyRequests, excess.status)
	require.Contains(t, excess.body, "ERR_SIDECAR_STREAM_LIMIT")
	require.Equal(t, http.StatusOK, openScopedTestStream(t, f, other).StatusCode)
}

func TestScopedAdminMutationRechecksAfterLockWait(t *testing.T) {
	srv := testServer(t)
	t.Cleanup(srv.Close)
	waiting := make(chan struct{})
	srv.admin.beforeAdminMu = func(*http.Request) { close(waiting) }
	f := newScopedFixture(t, srv, 0)
	writer := f.add(t, "writer", []string{sidecar.ScopeAdminWrite}, nil)
	f.add(t, "other", []string{sidecar.ScopeAdminRead}, nil)

	srv.admin.adminMu.Lock()
	locked := true
	defer func() {
		if locked {
			srv.admin.adminMu.Unlock()
		}
	}()
	r := f.request(t, http.MethodDelete, "/admin/topic-rules?topic=sample:locks", nil)
	f.sign(r, writer, nil, time.Now())
	type result struct {
		response *http.Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := f.client.Do(r)
		done <- result{resp, err}
	}()
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("mutation did not reach the admin lock")
	}
	writer.entry.Scopes = nil
	require.NoError(t, f.Set(writer.entry))
	srv.admin.adminMu.Unlock()
	locked = false
	outcome := <-done
	require.NoError(t, outcome.err)
	defer outcome.response.Body.Close()
	body, err := io.ReadAll(outcome.response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, outcome.response.StatusCode)
	require.Equal(t, `{"error":"forbidden"}`, strings.TrimSpace(string(body)))
}
