package gossip

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
)

const (
	catchUpContinuationPrefix = "continuation:"
	catchUpCursorVersion      = byte(1)
	catchUpCursorPlaintext    = 8 + 16
)

func newCatchUpCursorKey() (key [32]byte) {
	if _, err := rand.Read(key[:]); err != nil {
		panic("gossip: random catch-up cursor key unavailable")
	}
	return key
}

func (m *Manager) newCatchUpContinuation(requester, topic string, after envelope.PageCursor) *envelope.PageCursor {
	id, err := hex.DecodeString(after.ID)
	if err != nil || len(id) != 16 {
		return nil
	}
	block, err := aes.NewCipher(m.catchUpCursorKey[:])
	if err != nil {
		return nil
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil
	}
	plaintext := make([]byte, catchUpCursorPlaintext)
	binary.BigEndian.PutUint64(plaintext[:8], uint64(after.Timestamp))
	copy(plaintext[8:], id)
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic("gossip: random catch-up cursor nonce unavailable")
	}
	sealed := aead.Seal(nonce, nonce, plaintext, catchUpCursorAdditionalData(requester, topic))
	token := catchUpContinuationPrefix + base64.RawURLEncoding.EncodeToString(sealed)
	return &envelope.PageCursor{ID: token}
}

func (m *Manager) resolveCatchUpCursor(requester, topic string, cursor envelope.PageCursor) (envelope.PageCursor, bool) {
	if !strings.HasPrefix(cursor.ID, catchUpContinuationPrefix) {
		return cursor, true
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(cursor.ID, catchUpContinuationPrefix))
	if err != nil {
		return envelope.PageCursor{}, false
	}
	block, err := aes.NewCipher(m.catchUpCursorKey[:])
	if err != nil {
		return envelope.PageCursor{}, false
	}
	aead, err := cipher.NewGCM(block)
	if err != nil || len(sealed) != aead.NonceSize()+catchUpCursorPlaintext+aead.Overhead() {
		return envelope.PageCursor{}, false
	}
	plaintext, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], catchUpCursorAdditionalData(requester, topic))
	if err != nil || len(plaintext) != catchUpCursorPlaintext {
		return envelope.PageCursor{}, false
	}
	return envelope.PageCursor{
		Timestamp: int64(binary.BigEndian.Uint64(plaintext[:8])),
		ID:        hex.EncodeToString(plaintext[8:]),
	}, true
}

func catchUpCursorAdditionalData(requester, topic string) []byte {
	requester = strings.ToLower(requester)
	additional := make([]byte, 5+len(requester)+len(topic))
	additional[0] = catchUpCursorVersion
	binary.BigEndian.PutUint32(additional[1:5], uint32(len(requester)))
	copy(additional[5:], requester)
	copy(additional[5+len(requester):], topic)
	return additional
}
