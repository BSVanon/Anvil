package api

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// lockedBuffer collects log output and mesh bytes from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// meshCapture is a TCP proxy in front of a mesh listener that records each
// connection's bytes, one buffer per direction.
type meshCapture struct {
	addr    string
	mu      sync.Mutex
	conns   []net.Conn
	streams []*capturedStream
	wg      sync.WaitGroup
	ln      net.Listener
}

type capturedStream struct {
	fromClient bool // client frames are masked
	data       lockedBuffer
}

func newMeshCapture(t *testing.T, target string) *meshCapture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &meshCapture{addr: ln.Addr().String(), ln: ln}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			up, down := &capturedStream{fromClient: true}, &capturedStream{}
			c.mu.Lock()
			c.conns = append(c.conns, client, server)
			c.streams = append(c.streams, up, down)
			c.mu.Unlock()
			c.wg.Add(2)
			go func() { defer c.wg.Done(); io.Copy(io.MultiWriter(client, &down.data), server); client.Close() }()
			go func() { defer c.wg.Done(); io.Copy(io.MultiWriter(server, &up.data), client); server.Close() }()
		}
	}()
	return c
}

func (c *meshCapture) Close() {
	c.ln.Close()
	c.mu.Lock()
	for _, conn := range c.conns {
		conn.Close()
	}
	c.mu.Unlock()
	c.wg.Wait()
}

// View returns every captured byte plus each WebSocket frame's unmasked
// payload and, where the frame is a BRC-31 auth message, its decoded
// general payload, which the wire carries as a number array.
func (c *meshCapture) View() []byte {
	c.mu.Lock()
	streams := append([]*capturedStream(nil), c.streams...)
	c.mu.Unlock()
	var out bytes.Buffer
	for _, s := range streams {
		raw := s.data.Bytes()
		out.Write(raw)
		out.WriteByte('\n')
		for _, frame := range webSocketPayloads(raw) {
			out.Write(frame)
			out.WriteByte('\n')
			var msg auth.AuthMessage
			if json.Unmarshal(frame, &msg) == nil {
				out.Write(msg.Payload)
				out.WriteByte('\n')
			}
		}
	}
	return out.Bytes()
}

// webSocketPayloads parses the frames after the HTTP upgrade in one
// direction of a connection, unmasking client frames.
func webSocketPayloads(raw []byte) [][]byte {
	end := bytes.Index(raw, []byte("\r\n\r\n"))
	if end < 0 {
		return nil
	}
	b := raw[end+4:]
	var out [][]byte
	for len(b) >= 2 {
		masked := b[1]&0x80 != 0
		n := uint64(b[1] & 0x7f)
		off := 2
		switch n {
		case 126:
			if len(b) < 4 {
				return out
			}
			n, off = uint64(binary.BigEndian.Uint16(b[2:4])), 4
		case 127:
			if len(b) < 10 {
				return out
			}
			n, off = binary.BigEndian.Uint64(b[2:10]), 10
		}
		var key []byte
		if masked {
			if len(b) < off+4 {
				return out
			}
			key, off = b[off:off+4], off+4
		}
		if uint64(len(b)-off) < n {
			return out
		}
		payload := append([]byte(nil), b[off:off+int(n)]...)
		for i := range payload {
			if key != nil {
				payload[i] ^= key[i%4]
			}
		}
		out = append(out, payload)
		b = b[off+int(n):]
	}
	return out
}

// dumpLevelDBs returns every key and value of every LevelDB under root.
func dumpLevelDBs(t *testing.T, root string) [][2][]byte {
	t.Helper()
	var out [][2][]byte
	dbs := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Name() != "CURRENT" {
			return err
		}
		db, err := leveldb.OpenFile(filepath.Dir(path), &opt.Options{ReadOnly: true})
		if err != nil {
			return err
		}
		defer db.Close()
		dbs++
		iter := db.NewIterator(nil, nil)
		defer iter.Release()
		for iter.Next() {
			out = append(out, [2][]byte{append([]byte(nil), iter.Key()...), append([]byte(nil), iter.Value()...)})
		}
		return iter.Error()
	})
	if err != nil {
		t.Fatal(err)
	}
	if dbs == 0 {
		t.Fatalf("no database under %s", root)
	}
	return out
}

func waitForQueueCondition(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
