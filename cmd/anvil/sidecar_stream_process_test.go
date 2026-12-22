package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSidecarStreamsBuiltBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and starts the daemon")
	}
	next := make(chan struct{})
	worker := newLoopbackTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNoContent)
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: ready\n\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-next:
				_, _ = io.WriteString(w, "data: done\n\n")
			case <-r.Context().Done():
			}
		case "/echo":
			upgrader := websocket.Upgrader{}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			kind, body, err := conn.ReadMessage()
			if err == nil {
				err = conn.WriteMessage(kind, body)
			}
			if err != nil {
				t.Error(err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	node := newBootNode(t, "sidecar-streams", "")
	reg := sidecar.New(node.dataDir, nil)
	for name, fields := range map[string]string{"sse": `"base_path":"/events","stream":"response"`, "socket": `"base_path":"/echo","websocket":true`} {
		var entry sidecar.Entry
		wire := fmt.Sprintf(`{"name":%q,"upstream":%q,"auth":"none",%s}`, name, worker.URL, fields)
		require.NoError(t, json.Unmarshal([]byte(wire), &entry))
		require.NoError(t, reg.Add(entry))
	}

	binary := filepath.Join(t.TempDir(), "anvil")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	buildContext, cancelBuild := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancelBuild()
	out, err := exec.CommandContext(buildContext, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", binary, ".").CombinedOutput()
	require.NoError(t, err, "%s", out)
	node.cmd = exec.Command(binary, "-config", node.configPath)
	node.start(t)
	node.waitForReady(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 3 * time.Second}
	require.Eventually(t, func() bool {
		req, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+node.apiListen+"/admin/sidecars", nil)
		if requestErr != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+node.authToken)
		status, statusErr := client.Do(req)
		if statusErr != nil {
			return false
		}
		defer status.Body.Close()
		var listings struct {
			Sidecars []struct {
				Health string `json:"health"`
			} `json:"sidecars"`
		}
		if status.StatusCode != http.StatusOK || json.NewDecoder(status.Body).Decode(&listings) != nil || len(listings.Sidecars) != 2 {
			return false
		}
		return listings.Sidecars[0].Health == "healthy" && listings.Sidecars[1].Health == "healthy"
	}, 6*time.Second, 50*time.Millisecond)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+node.apiListen+"/svc/sse", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err, "SSE headers must arrive while the worker is still open")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer resp.Body.Close()
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	body := bufio.NewReader(resp.Body)
	line, err := body.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: ready\n", line)
	close(next)
	rest, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, "\ndata: done\n\n", string(rest))

	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	ws, _, err := dialer.DialContext(ctx, "ws://"+node.apiListen+"/svc/socket", nil)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(3*time.Second)))
	require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte("echo through Anvil")))
	kind, payload, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, kind)
	require.Equal(t, "echo through Anvil", string(payload))
}
