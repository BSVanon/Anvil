package logaddr

import (
	"strings"
	"testing"
)

func TestLogPrivacyPeerFrameSources(t *testing.T) {
	fixture := map[string]string{
		"go.mod": fixtureGoMod + `
require (
	github.com/bsv-blockchain/go-sdk v0.0.0
	github.com/libsv/go-p2p v0.0.0
	golang.org/x/net v0.0.0
)
replace github.com/bsv-blockchain/go-sdk => ./deps/sdk
replace github.com/libsv/go-p2p => ./deps/p2p
replace golang.org/x/net => ./deps/net
`,
		"deps/sdk/go.mod": "module github.com/bsv-blockchain/go-sdk\n\ngo 1.21\n",
		"deps/sdk/auth/auth.go": `package auth
import "context"
type Key struct{}
type Peer struct{}
func (*Peer) ListenForGeneralMessages(func(context.Context, *Key, []byte) error) {}`,
		"deps/net/go.mod": "module golang.org/x/net\n\ngo 1.21\n",
		"deps/net/websocket/websocket.go": `package websocket
type Conn struct{}
type Codec struct{}
var Message Codec
func (Codec) Receive(*Conn, any) error { return nil }`,
		"deps/p2p/go.mod": "module github.com/libsv/go-p2p\n\ngo 1.21\n",
		"deps/p2p/wire/wire.go": `package wire
type Message interface { Command() string }
func ReadMessage() (Message, []byte, error) { return nil, nil, nil }`,
		"internal/gossip/gossip.go": `package gossip
import ("context"; "encoding/json"; "log/slog"; "github.com/bsv-blockchain/go-sdk/auth"; "golang.org/x/net/websocket")
type frame struct { Topic string; Count int }
func dispatch(data []byte) {
	var f frame
	json.Unmarshal(data, &f)
	slog.Warn("topic", "topic", f.Topic) // want sink
	slog.Warn("count", "count", f.Count)
}
func callback(peer *auth.Peer) {
	peer.ListenForGeneralMessages(func(_ context.Context, _ *auth.Key, payload []byte) error {
		dispatch(payload) // want
		return nil
	})
}
func receive(conn *websocket.Conn) {
	var raw []byte
	websocket.Message.Receive(conn, &raw)
	dispatch(raw) // want
}
func local() { dispatch([]byte("{}")) }`,
		"internal/p2p/peer.go": `package p2p
import ("log/slog"; "github.com/libsv/go-p2p/wire")
func read() {
	msg, raw, err := wire.ReadMessage()
	slog.Warn("command", "command", msg.Command()) // want
	slog.Warn("raw", "raw", string(raw)) // want
	slog.Warn("error", "error", err) // want
	slog.Warn("size", "size", len(raw))
}`,
	}
	assertPeerSourceFindings(t, fixture)
}

func TestLogPrivacyStoredPeerAddressSources(t *testing.T) {
	fixture := map[string]string{
		"internal/config/config.go": `package config
type MeshConfig struct { Seeds []string; Name string }`,
		"go.mod": fixtureGoMod + `
require github.com/bsv-blockchain/go-sdk v0.0.0
replace github.com/bsv-blockchain/go-sdk => ./deps/sdk
`,
		"deps/sdk/go.mod": "module github.com/bsv-blockchain/go-sdk\n\ngo 1.21\n",
		"deps/sdk/auth/auth.go": `package auth
type PeerSession struct { PeerIdentityKey string }
func Connect(endpoint string) (PeerSession, error) { return PeerSession{}, nil }
`,
		"internal/doctor/inputs.go": `package doctor
type Inputs struct { MeshSeeds []string; DataDir string }`,
		"internal/gossip/gossip.go": `package gossip
import ("fmt"; "log/slog"; "net/http"; "fixture/internal/logaddr"; "fixture/internal/config"; "fixture/internal/doctor"; "github.com/bsv-blockchain/go-sdk/auth")
type MeshPeer struct { Endpoint string; Label string }
type unrelated struct { Endpoint string }
func report(peer *MeshPeer, configuration config.MeshConfig, unrelated unrelated, r *http.Request) {
	slog.Warn("peer", "endpoint", peer.Endpoint) // want
	peer.Endpoint = peer.Endpoint + "/mesh"
	slog.Warn("label", "label", peer.Label)
	slog.Warn("redacted", "endpoint", logaddr.Value(peer.Endpoint))
	slog.Warn("unrelated", "endpoint", unrelated.Endpoint)
	for _, endpoint := range configuration.Seeds { slog.Warn("seed", "endpoint", endpoint) } // want
	slog.Warn("configuration", "name", configuration.Name)
	positional := config.MeshConfig{configuration.Seeds, "fixed"}
	slog.Warn("positional", "name", positional.Name)
	slog.Warn("positional seeds", "seeds", positional.Seeds) // want
	slog.Warn("whole config", "config", positional) // want
	slog.Warn("whole peer", "peer", peer) // want
	forwarded := config.MeshConfig{[]string{r.Header.Get("X-Forwarded-For")}, "fixed"}
	slog.Warn("forwarded positional name", "name", forwarded.Name)
	slog.Warn("forwarded positional seeds", "seeds", forwarded.Seeds) // want
	var boxedConfig any = forwarded
	slog.Warn("boxed config", "config", boxedConfig) // want
	var boxedPeer any = peer
	slog.Warn("boxed peer", "peer", boxedPeer) // want
	slog.Warn(fmt.Sprintf("%T", configuration))
	slog.Warn("wrapped peer", slog.Any("peer", peer)) // want
	slog.Warn("wrapped label", slog.Any("label", peer.Label))
	formatted := fmt.Sprintf("%+v", peer)
	slog.Warn("formatted whole peer", "peer", formatted) // want
	diagnostics := doctor.Inputs{MeshSeeds: configuration.Seeds, DataDir: "fixed"}
	slog.Warn("doctor", "data_dir", diagnostics.DataDir)
	slog.Warn("doctor", "seeds", diagnostics.MeshSeeds) // want
	session, err := auth.Connect(peer.Endpoint)
	slog.Warn("identity", "authenticated_key", session.PeerIdentityKey)
	slog.Warn("connect", "error", err) // want
}`,
		"internal/p2p/peer.go": `package p2p
import ("log/slog"; "fixture/internal/logaddr")
type MempoolMonitor struct { addr string }
func (m *MempoolMonitor) report() {
	slog.Warn("monitor", "peer", m.addr) // want
	slog.Warn("redacted", "peer", logaddr.Value(m.addr))
}`,
	}
	assertPeerSourceFindings(t, fixture)
}

func assertPeerSourceFindings(t *testing.T, fixture map[string]string) {
	t.Helper()
	type site struct {
		file string
		line int
	}
	found := map[site]int{}
	for _, f := range scanFixture(t, fixture) {
		for file := range fixture {
			if strings.HasSuffix(f.pos.Filename, "/"+file) {
				found[site{file, f.pos.Line}]++
				break
			}
		}
	}
	for file, source := range fixture {
		for i, line := range strings.Split(source, "\n") {
			want := 0
			if strings.HasSuffix(line, "// want") {
				want = 1
			}
			if got := found[site{file, i + 1}]; got != want {
				t.Errorf("%s:%d: %d findings, want %d: %s", file, i+1, got, want, line)
			}
		}
	}
}
