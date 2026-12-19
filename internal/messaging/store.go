package messaging

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/store"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	MaxMessageBoxBytes  = 128
	MaxMessageBodyBytes = 1 << 20
	expiryChunkSize     = 1000
)

var (
	ListResponseMaxMessages  = 10000
	ListResponseMaxBodyBytes = 32 << 20

	ErrInvalidRecipient    = errors.New("invalid recipient public key")
	ErrInvalidOriginNode   = errors.New("invalid origin node public key")
	ErrInvalidSender       = errors.New("invalid sender public key")
	ErrInvalidMessageID    = errors.New("invalid message ID")
	ErrDuplicateMessage    = errors.New("duplicate message")
	ErrInvalidMessageBox   = errors.New("messageBox required")
	ErrMessageBoxTooLarge  = errors.New("messageBox exceeds 128 bytes")
	ErrMessageBodyTooLarge = errors.New("message body exceeds 1 MiB")
	ErrInvalidMessageBody  = errors.New("message body required")
	ErrPairQuota           = errors.New("sender-recipient quota exceeded")
	ErrInboxQuota          = errors.New("recipient inbox quota exceeded")
	ErrStoreFull           = errors.New("node message store full")
)

// Message is the gossip wire type. Storage-only fields must never be added here.
type Message struct {
	MessageID  string `json:"messageId"`
	Sender     string `json:"sender"`
	Recipient  string `json:"recipient"`
	MessageBox string `json:"messageBox"`
	Body       string `json:"body"`
	Timestamp  int64  `json:"timestamp"`
}

// StoredMessage is the list/SSE view. ReceivedAt is deliberately omitted from JSON.
type StoredMessage struct {
	Message
	AttestedBy string `json:"senderAttestedBy"`
	// Toll is the node-set receipt of a paid queue toll (toll.go): it is
	// part of the owner's own copy, shown on the owner's read paths and
	// deleted with the message. It is never part of Message, so no gossip
	// or batch copy carries it and a client cannot set it.
	Toll       *TollReceipt `json:"toll,omitempty"`
	ReceivedAt int64        `json:"-"`
	// ExpiryBase is the "ex:" index timestamp (see copy_ttl.go): zero
	// means "use ReceivedAt", which is both every older record's
	// real value and the default for a record stored at ttl_seconds.
	ExpiryBase int64 `json:"-"`
	// EgressFloor is local storage metadata and must never enter Message.
	EgressFloor envelope.EgressFloor `json:"-"`
}

type diskRecord struct {
	Message
	AttestedBy string       `json:"senderAttestedBy"`
	Toll       *TollReceipt `json:"toll,omitempty"`
	ReceivedAt int64        `json:"receivedAt"`
	// ExpiryBase is additive: absent on any record written before
	// per-copy expiry existed, which decodes it to the Go zero value — quota.go's
	// read/write sites treat that as "equals ReceivedAt" uniformly, so
	// old records keep their original expiry with no migration.
	ExpiryBase int64 `json:"expiryBase,omitempty"`
	// Absent on pre-upgrade records; decoding maps zero to members_only.
	EgressFloor envelope.EgressFloor `json:"egressFloor,omitempty"`
}

type Options struct {
	TTLSeconds       int64
	MaxPairMessages  int64
	MaxPairBytes     int64
	MaxInboxMessages int64
	MaxInboxBytes    int64
	MaxStoreMessages int64
	MaxStoreBytes    int64
	MigrationStarted func(string) error
}

type Store struct {
	sidecarEvents atomic.Pointer[func(recipient, messageID string)]

	db   *leveldb.DB
	opts Options

	writeMu sync.Mutex
	seq     uint64
	now     func() time.Time

	notifier   *notificationDispatcher
	closed     bool
	closeDone  chan struct{}
	closeError error

	onListIterate func()
}

func NewStore(path string, opts Options) (*Store, error) {
	db, err := store.OpenWithRecover(path, nil)
	if err != nil {
		return nil, fmt.Errorf("open message store: %w", err)
	}
	s := &Store{db: db, opts: normalizeOptions(opts), now: time.Now}
	if s.seq, err = readUint64(db, keyMetaSeq); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read message sequence: %w", err)
	}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.startNotificationDispatcher()
	return s, nil
}

func (s *Store) Send(msg *Message, originNode string) (string, error) {
	return s.SendWithToll(msg, originNode, nil)
}

// SendWithToll is Send for a paid queue's toll delivery: toll is stored with
// the message as the owner's receipt. Only the node's queue sink calls it.
func (s *Store) SendWithToll(msg *Message, originNode string, toll *TollReceipt) (string, error) {
	clientID := msg != nil && msg.MessageID != ""
	id, record, err := s.prepareSend(msg, originNode)
	if err != nil {
		return "", err
	}
	record.Toll = toll
	if clientID {
		inserted, existing, err := s.insertAndNotifyByMessageID(record, false)
		if err != nil {
			return "", err
		}
		if !inserted {
			if existing != nil {
				*msg = existing.Message
				return id, nil
			}
			return "", ErrDuplicateMessage
		}
		return id, nil
	}
	inserted, err := s.insertAndNotifyChecked(record, false)
	if err != nil {
		return "", err
	}
	if !inserted {
		return "", ErrDuplicateMessage
	}
	return id, nil
}

// prepareSend runs Send's validation and ID-minting. Shared with
// SendElsewhere (copy_ttl.go): a locally-originated message goes through
// the same checks regardless of which TTL or store decision the Home
// Rule picks for its recipient. The returned record's ExpiryBase is left
// zero (equals ReceivedAt, i.e. ttl_seconds); SendElsewhere overrides it
// for the Elsewhere row of the "API send" table.
func (s *Store) prepareSend(msg *Message, originNode string) (string, *StoredMessage, error) {
	if err := validateMessage(msg, false); err != nil {
		return "", nil, err
	}
	originNode = strings.ToLower(originNode)
	if originNode != "" {
		if _, err := parseCompressedKey(originNode); err != nil {
			return "", nil, ErrInvalidOriginNode
		}
	}
	msg.Sender = strings.ToLower(msg.Sender)
	msg.Recipient = strings.ToLower(msg.Recipient)
	if msg.Timestamp == 0 {
		msg.Timestamp = s.now().Unix()
	}
	// A client-supplied ID (the canonical nested send body) is kept; a send
	// that names none gets a generated one, exactly as before.
	id := msg.MessageID
	if id == "" {
		var err error
		if id, err = NewMessageID(msg, originNode); err != nil {
			return "", nil, err
		}
	} else if err := ValidateClientMessageID(id); err != nil {
		return "", nil, err
	}
	msg.MessageID = id
	record := &StoredMessage{
		Message: *msg, AttestedBy: "local", ReceivedAt: s.now().Unix(),
		EgressFloor: envelope.EgressPublicOK,
	}
	return id, record, nil
}

func (s *Store) Deliver(msg *Message, attestedBy string, floors ...envelope.EgressFloor) (bool, error) {
	if err := ValidateForwardMessage(msg); err != nil {
		return false, err
	}
	stored := *msg
	stored.Sender = strings.ToLower(stored.Sender)
	stored.Recipient = strings.ToLower(stored.Recipient)
	record := &StoredMessage{
		Message: stored, AttestedBy: strings.ToLower(attestedBy), ReceivedAt: s.now().Unix(),
		EgressFloor: deliveredFloor(floors),
	}
	return s.insertAndNotify(record)
}

func (s *Store) List(recipient, messageBox string) ([]*StoredMessage, error) {
	return s.ListN(recipient, messageBox, 0)
}

func (s *Store) ListN(recipient, messageBox string, limit int) ([]*StoredMessage, error) {
	recipient, err := normalizeRecipient(recipient)
	if err != nil {
		return nil, err
	}
	if err := validateMessageBox(messageBox); err != nil {
		return nil, err
	}
	results := make([]*StoredMessage, 0)
	bodyBytes := 0
	iter := s.db.NewIterator(util.BytesPrefix(primaryPrefix(recipient, messageBox)), nil)
	defer iter.Release()
	for iter.Next() {
		if s.onListIterate != nil {
			s.onListIterate()
		}
		record, err := decodeRecord(iter.Value())
		if err != nil || record.Recipient != recipient || record.MessageBox != messageBox {
			continue
		}
		// The body budget bounds every page; the message cap applies when no limit is given.
		if len(results) > 0 && ((limit == 0 && len(results) >= ListResponseMaxMessages) ||
			bodyBytes+len(record.Body) > ListResponseMaxBodyBytes) {
			break
		}
		results = append(results, record)
		bodyBytes += len(record.Body)
		if limit > 0 && len(results) >= limit {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}
	return results, nil
}

func (s *Store) ExpireOld() int {
	defer s.expireAckTombstones()
	cutoff := s.now().Unix() - s.opts.TTLSeconds
	expired := 0
	deletionErrors := 0
	defer func() {
		if deletionErrors > 0 {
			log.Printf("messagebox store expiry: %d deletion errors", deletionErrors)
		}
	}()
	for {
		expiryKeys, primaries := s.expiredKeys(cutoff, expiryChunkSize)
		if len(expiryKeys) == 0 {
			return expired
		}
		processed := 0
		s.writeMu.Lock()
		for i, primary := range primaries {
			ok, err := s.deletePrimaryLocked(primary)
			if err != nil {
				deletionErrors++
				continue
			}
			if ok {
				expired++
				processed++
				continue
			}
			batch := new(leveldb.Batch)
			batch.Delete(expiryKeys[i])
			if err := s.db.Write(batch, nil); err == nil {
				processed++
			} else {
				deletionErrors++
			}
		}
		s.writeMu.Unlock()
		if processed == 0 {
			return expired
		}
	}
}

func (s *Store) Count() int {
	c, err := readCounter(s.db, keyNodeCounter)
	if err != nil {
		return 0
	}
	return int(c.Count)
}

func validateMessage(msg *Message, migration bool) error {
	if msg == nil {
		return errors.New("message required")
	}
	if !migration {
		if _, err := normalizeRecipient(msg.Recipient); err != nil {
			return err
		}
		if err := validateMessageBox(msg.MessageBox); err != nil {
			return err
		}
	}
	if msg.Body == "" {
		return ErrInvalidMessageBody
	}
	if len(msg.Body) > MaxMessageBodyBytes {
		return ErrMessageBodyTooLarge
	}
	return nil
}

func validateMessageBox(box string) error {
	if box == "" {
		return ErrInvalidMessageBox
	}
	if len(box) > MaxMessageBoxBytes {
		return ErrMessageBoxTooLarge
	}
	for i := range box {
		if box[i] < 0x20 || box[i] == 0x7f {
			return ErrInvalidMessageBox
		}
	}
	return nil
}

func validateDeliveryEnvelope(msg *Message) error {
	if msg == nil {
		return errors.New("message required")
	}
	if _, err := parseCompressedKey(msg.Sender); err != nil {
		return ErrInvalidSender
	}
	return ValidateClientMessageID(msg.MessageID)
}

// ValidateForwardMessage validates an incoming gossip message without storing it.
func ValidateForwardMessage(msg *Message) error {
	if err := validateDeliveryEnvelope(msg); err != nil {
		return err
	}
	return validateMessage(msg, false)
}

func normalizeRecipient(recipient string) (string, error) {
	recipient = strings.ToLower(recipient)
	if _, err := parseCompressedKey(recipient); err != nil {
		return "", ErrInvalidRecipient
	}
	return recipient, nil
}

func parseCompressedKey(value string) (*ec.PublicKey, error) {
	if len(value) != 66 {
		return nil, ErrInvalidRecipient
	}
	b, err := decodeHex(value)
	if err != nil || len(b) != 33 || (b[0] != 2 && b[0] != 3) {
		return nil, ErrInvalidRecipient
	}
	return ec.PublicKeyFromBytes(b)
}

func (s *Store) SetSidecarEvents(record func(recipient, messageID string)) {
	s.sidecarEvents.Store(&record)
}
