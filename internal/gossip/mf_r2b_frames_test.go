package gossip

import (
	"strings"
	"sync"
)

// mfFrameLog records every application frame a manager writes, per
// destination, so a test can assert on what a peer was sent rather than on an
// absent error.
type mfFrameLog struct {
	mu     sync.Mutex
	frames []mfFrame
}

type mfFrame struct {
	identity string
	path     sendPath
	kind     MessageType
	raw      string
}

func recordFrames(manager *Manager) *mfFrameLog {
	log := &mfFrameLog{}
	manager.applicationWriteHook = func(identity string, path sendPath, payload []byte) {
		frame := mfFrame{identity: identity, path: path, raw: string(payload)}
		if message, err := Decode(payload); err == nil {
			frame.kind = message.Type
		}
		log.mu.Lock()
		log.frames = append(log.frames, frame)
		log.mu.Unlock()
	}
	return log
}

// to returns the frames written to identity.
func (l *mfFrameLog) to(identity string) []mfFrame {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []mfFrame
	for _, frame := range l.frames {
		if frame.identity == identity {
			out = append(out, frame)
		}
	}
	return out
}

// kinds counts frames of one message type written to identity.
func (l *mfFrameLog) kinds(identity string, kind MessageType) int {
	count := 0
	for _, frame := range l.to(identity) {
		if frame.kind == kind {
			count++
		}
	}
	return count
}

// containing returns the frames written to identity whose bytes contain any
// of the needles.
func (l *mfFrameLog) containing(identity string, needles ...string) []mfFrame {
	var out []mfFrame
	for _, frame := range l.to(identity) {
		for _, needle := range needles {
			if needle != "" && strings.Contains(frame.raw, needle) {
				out = append(out, frame)
				break
			}
		}
	}
	return out
}
