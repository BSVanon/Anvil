package push

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// Scope kinds: what a subscription wakes for.
const (
	ScopeMessageBox = "messageBox"
	ScopeQueue      = "queue"
)

// Bounds on what a registration may carry.
const (
	maxDeviceIDBytes = 128
	maxScopeBytes    = 128
	maxEndpointBytes = 2048
)

var (
	// ErrInvalid is returned for a malformed registration. Its text names no
	// value the caller sent.
	ErrInvalid = errors.New("push: invalid subscription")
	// ErrOwnerLimit is returned when an owner already holds the most devices.
	ErrOwnerLimit = errors.New("push: this identity holds the most devices allowed")
	// ErrStoreLimit is returned when the node already holds the most subscriptions.
	ErrStoreLimit = errors.New("push: this node holds the most subscriptions allowed")
)

// Scope names what a subscription wakes for: arrivals in one of the owner's
// message boxes (Kind messageBox, Name the box), or in one of the owner's
// capability queues (Kind queue, Name the queue ID).
type Scope struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Subscription is one device of one owner. It is immutable once stored; a new
// registration of the same device replaces it. It holds a capability URL and
// possibly a private key, so it prints as a fixed string; the owner-facing view
// is Device.
type Subscription struct {
	Owner    string `json:"owner"`
	DeviceID string `json:"deviceId"`
	Endpoint string `json:"endpoint"`
	Scope    Scope  `json:"scope"`
	// VAPIDPrivate and VAPIDPublic are the owner-supplied pair, or empty to
	// sign with the node's key.
	VAPIDPrivate string `json:"vapidPrivate,omitempty"`
	VAPIDPublic  string `json:"vapidPublic,omitempty"`
	CreatedAt    int64  `json:"createdAt"`
	LastUsed     int64  `json:"lastUsed"`

	key *ecdsa.PrivateKey // parsed VAPIDPrivate; nil means the node's key
}

// String hides the endpoint and keys from every formatted print.
func (Subscription) String() string { return "push.Subscription{redacted}" }

// GoString hides the endpoint and keys from %#v.
func (Subscription) GoString() string { return "push.Subscription{redacted}" }

// Device is the owner-facing view of a subscription: the endpoint's origin
// only, never the endpoint, a key or the node's own key.
type Device struct {
	DeviceID       string `json:"deviceId"`
	Platform       string `json:"platform"`
	Scope          Scope  `json:"scope"`
	CreatedAt      int64  `json:"createdAt"`
	LastUsed       int64  `json:"lastUsed"`
	EndpointOrigin string `json:"endpointOrigin"`
}

// Limits bound the store.
type Limits struct {
	MaxPerOwner int
	MaxTotal    int
}

type entry struct {
	sub      *Subscription
	lastUsed int64
	dirty    bool
}

// Store holds the node's VAPID key and every subscription under one
// directory, mode 0700, each file mode 0600, written atomically and synced.
type Store struct {
	dir     string
	limits  Limits
	nodeKey *ecdsa.PrivateKey
	nodePub string
	now     func() time.Time

	mu    sync.Mutex
	subs  map[string]map[string]*entry // owner -> device -> entry
	total int
}

// Open opens the store at dir, creating it and the node's VAPID key as needed.
func Open(dir string, limits Limits) (*Store, error) {
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	if err := ensureDir(filepath.Join(dir, "subs")); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, limits: limits, now: time.Now, subs: make(map[string]map[string]*entry)}
	key, err := loadOrCreateNodeKey(filepath.Join(dir, "vapid.key"))
	if err != nil {
		return nil, err
	}
	s.nodeKey = key
	if s.nodePub, err = EncodePublic(&key.PublicKey); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func loadOrCreateNodeKey(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		key, perr := ParsePrivate(string(raw))
		if perr != nil {
			return nil, errors.New("push: the node's VAPID key file is unreadable")
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("push: read the node's VAPID key: %w", err)
	}
	key, err := GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("push: generate the node's VAPID key: %w", err)
	}
	enc, err := EncodePrivate(key)
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(path, []byte(enc+"\n")); err != nil {
		return nil, err
	}
	return key, nil
}

// load reads the subscriptions. It first deletes the temporary files a crash
// left behind, which can hold an owner's key; a subscription file it cannot
// read is skipped, left in place and counted.
func (s *Store) load() error {
	dir := filepath.Join(s.dir, "subs")
	removeTemps(s.dir)
	removeTemps(dir)
	names, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("push: read subscriptions: %w", err)
	}
	for _, n := range names {
		if n.IsDir() || !strings.HasSuffix(n.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, n.Name()))
		if err != nil {
			pushesUnreadable.Inc()
			continue
		}
		var sub Subscription
		if json.Unmarshal(raw, &sub) != nil || sub.Owner == "" || sub.DeviceID == "" {
			pushesUnreadable.Inc()
			continue
		}
		if sub.VAPIDPrivate != "" {
			if sub.key, err = ParsePair(sub.VAPIDPrivate, sub.VAPIDPublic); err != nil {
				pushesUnreadable.Inc()
				continue
			}
		}
		s.insertLocked(&sub, sub.LastUsed, false)
	}
	return nil
}

func (s *Store) insertLocked(sub *Subscription, lastUsed int64, dirty bool) {
	devices := s.subs[sub.Owner]
	if devices == nil {
		devices = make(map[string]*entry)
		s.subs[sub.Owner] = devices
	}
	if devices[sub.DeviceID] == nil {
		s.total++
	}
	devices[sub.DeviceID] = &entry{sub: sub, lastUsed: lastUsed, dirty: dirty}
}

// NodePublicKey is the node's VAPID public key, which an app passes as the
// applicationServerKey when it subscribes without a key of its own.
func (s *Store) NodePublicKey() string { return s.nodePub }

func fileName(owner, deviceID string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + deviceID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func validText(v string, max int) bool {
	if v == "" || len(v) > max || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// CheckEndpoint refuses an endpoint a Public client may not reach: any scheme
// but https, credentials, a private or reserved address, an over-long URL. It
// does not resolve the name; the send dials only addresses the guard accepts.
// It returns the endpoint's origin (RFC 6454: lower-case scheme and host, the
// default port dropped).
func CheckEndpoint(raw string) (string, error) {
	if len(raw) == 0 || len(raw) > maxEndpointBytes || !utf8.ValidString(raw) {
		return "", ErrInvalid
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" || !strings.EqualFold(u.Scheme, "https") {
		return "", ErrInvalid
	}
	if err := netguard.CheckPublicURL(u); err != nil {
		return "", ErrInvalid
	}
	return originOf(u), nil
}

// originOf is the RFC 6454 origin of an https URL: the scheme and host in
// lower case, and the port only when it is not 443.
func originOf(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return "https://" + host
}

// Put stores sub, replacing the owner's registration of the same device, which
// is how a key is rotated. It checks the fields and the limits.
func (s *Store) Put(sub Subscription) error {
	if !validText(sub.DeviceID, maxDeviceIDBytes) || !validText(sub.Scope.Name, maxScopeBytes) ||
		(sub.Scope.Kind != ScopeMessageBox && sub.Scope.Kind != ScopeQueue) || sub.Owner == "" {
		return ErrInvalid
	}
	if _, err := CheckEndpoint(sub.Endpoint); err != nil {
		return err
	}
	if (sub.VAPIDPrivate == "") != (sub.VAPIDPublic == "") {
		return ErrKeyMismatch
	}
	if sub.VAPIDPrivate != "" {
		key, err := ParsePair(sub.VAPIDPrivate, sub.VAPIDPublic)
		if err != nil {
			return err
		}
		sub.key = key
		// Store the canonical encoding of the parsed keys, never the client's
		// string: a padded or whitespace-wrapped key would otherwise reach
		// the k= parameter as sent.
		if sub.VAPIDPrivate, err = EncodePrivate(key); err != nil {
			return err
		}
		if sub.VAPIDPublic, err = EncodePublic(&key.PublicKey); err != nil {
			return err
		}
	}
	sub.CreatedAt = s.now().Unix()
	sub.LastUsed = 0
	raw, err := json.Marshal(&sub)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, replacing := s.subs[sub.Owner][sub.DeviceID]
	if !replacing {
		if len(s.subs[sub.Owner]) >= s.limits.MaxPerOwner {
			return ErrOwnerLimit
		}
		if s.total >= s.limits.MaxTotal {
			return ErrStoreLimit
		}
	}
	if err := writeAtomic(filepath.Join(s.dir, "subs", fileName(sub.Owner, sub.DeviceID)), raw); err != nil {
		return err
	}
	s.insertLocked(&sub, 0, false)
	return nil
}

// Delete removes the owner's subscription and its key. It reports whether one
// existed.
func (s *Store) Delete(owner, deviceID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(owner, deviceID)
}

// DeleteIf removes the subscription only while it is still sub, so a send that
// raced a re-registration does not delete the new one.
func (s *Store) DeleteIf(sub *Subscription) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.subs[sub.Owner][sub.DeviceID]; e == nil || e.sub != sub {
		return false, nil
	}
	return s.deleteLocked(sub.Owner, sub.DeviceID)
}

func (s *Store) deleteLocked(owner, deviceID string) (bool, error) {
	if s.subs[owner][deviceID] == nil {
		return false, nil
	}
	path := filepath.Join(s.dir, "subs", fileName(owner, deviceID))
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("push: remove subscription: %w", err)
	}
	_ = syncDir(filepath.Join(s.dir, "subs"))
	delete(s.subs[owner], deviceID)
	if len(s.subs[owner]) == 0 {
		delete(s.subs, owner)
	}
	s.total--
	return true, nil
}

// List returns the owner's devices, oldest first, as the owner may see
// them.
func (s *Store) List(owner string) []Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Device, 0, len(s.subs[owner]))
	for _, e := range s.subs[owner] {
		origin, _ := CheckEndpoint(e.sub.Endpoint)
		out = append(out, Device{
			DeviceID: e.sub.DeviceID, Platform: "web", Scope: e.sub.Scope,
			CreatedAt: e.sub.CreatedAt, LastUsed: e.lastUsed, EndpointOrigin: origin,
		})
	}
	sortDevices(out)
	return out
}

// Match returns the owner's subscriptions for scope.
func (s *Store) Match(owner string, scope Scope) []*Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	devices := s.subs[owner]
	if len(devices) == 0 {
		return nil
	}
	var out []*Subscription
	for _, e := range devices {
		if e.sub.Scope == scope {
			out = append(out, e.sub)
		}
	}
	return out
}

// Current reports whether sub is still the stored registration of its device.
func (s *Store) Current(sub *Subscription) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.subs[sub.Owner][sub.DeviceID]
	return e != nil && e.sub == sub
}

// Count is the number of subscriptions on the node.
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}
