package capbox

import "github.com/BSVanon/Anvil/internal/envelope"

type homeEgressFloor = envelope.EgressFloor

// HomeSecret is the only secret material copied between an owner's homes: a
// one-way hash and its optional rotation-grace deadline.
type HomeSecret struct {
	Hash       string `json:"hash"`
	ValidUntil int64  `json:"validUntil,omitempty"`
}

type HomeFeedSetup struct {
	MaxAgeSeconds int64 `json:"maxAgeSeconds"`
	MaxPosts      int   `json:"maxPosts"`
	MaxBytes      int64 `json:"maxBytes"`
}

type HomeMemberSetup struct {
	ID        string       `json:"id"`
	CreatedAt int64        `json:"createdAt"`
	Secrets   []HomeSecret `json:"secretHashes"`
}

// HomeSetupCopy is a complete, versioned queue or feed setup snapshot. It
// deliberately excludes plaintext secrets, sender state, and suspension keys.
type HomeSetupCopy struct {
	ID             string               `json:"id"`
	Kind           string               `json:"kind"`
	Owner          string               `json:"owner"`
	Version        uint64               `json:"version"`
	Deleted        bool                 `json:"deleted,omitempty"`
	Mode           string               `json:"mode,omitempty"`
	MessageBox     string               `json:"messageBox,omitempty"`
	CreatedAt      int64                `json:"createdAt,omitempty"`
	ExpiresAt      int64                `json:"expiresAt,omitempty"`
	RevokedAt      int64                `json:"revokedAt,omitempty"`
	SecretHashes   []HomeSecret         `json:"secretHashes,omitempty"`
	RatePerMinute  int                  `json:"ratePerMinute,omitempty"`
	MaxMessages    int                  `json:"maxMessages,omitempty"`
	MaxBytes       int64                `json:"maxBytes,omitempty"`
	SecureFirstUse bool                 `json:"secureFirstUse,omitempty"`
	Feed           *HomeFeedSetup       `json:"feed,omitempty"`
	Members        []HomeMemberSetup    `json:"members,omitempty"`
	EgressFloor    envelope.EgressFloor `json:"egressFloor,omitempty"`
}

// HomeFeedCopy carries one immutable post or its deletion marker. Post bodies
// remain opaque strings and retain the original post ID at every home.
type HomeFeedCopy struct {
	Owner       string               `json:"owner"`
	Feed        string               `json:"feed"`
	Post        *FeedPost            `json:"post,omitempty"`
	DeletedID   string               `json:"deletedId,omitempty"`
	DeletedAt   int64                `json:"deletedAt,omitempty"`
	EgressFloor envelope.EgressFloor `json:"egressFloor,omitempty"`
}

type HomeEvent struct {
	Owner          string
	Setup          *HomeSetupCopy
	Feed           *HomeFeedCopy
	QueueMessageID string
}

// SetHomeHook installs the named-home replication hook. It is independent of
// the arrival hook used for local push notifications.
func (s *Store) SetHomeHook(fn func(HomeEvent)) { s.homeHook.Store(&fn) }

type homeFloorResolver func(string) envelope.EgressFloor

// SetHomeFloorResolver supplies the protected-ingress floor when a local item
// is stored. The store persists that floor alongside the opaque item.
func (s *Store) SetHomeFloorResolver(fn func(string) envelope.EgressFloor) {
	resolver := homeFloorResolver(fn)
	s.homeFloor.Store(&resolver)
}

func (s *Store) currentHomeFloor(owner string) envelope.EgressFloor {
	if resolver := s.homeFloor.Load(); resolver != nil && *resolver != nil {
		floor := (*resolver)(owner)
		if validStoredHomeFloor(floor) {
			return floor
		}
	}
	return envelope.EgressPublicOK
}

func validStoredHomeFloor(floor envelope.EgressFloor) bool {
	return floor == envelope.EgressPublicOK || floor == envelope.EgressMembersOnly
}

func mergeStoredHomeFloor(a, b envelope.EgressFloor) envelope.EgressFloor {
	if a == envelope.EgressMembersOnly || b == envelope.EgressMembersOnly {
		return envelope.EgressMembersOnly
	}
	return envelope.EgressPublicOK
}

func storedHomeFloor(floor *envelope.EgressFloor) envelope.EgressFloor {
	if floor == nil || !validStoredHomeFloor(*floor) {
		return envelope.EgressMembersOnly
	}
	return *floor
}

func homeFloorPointer(floor envelope.EgressFloor) *envelope.EgressFloor {
	value := floor
	return &value
}

func (s *Store) emitHome(event HomeEvent) {
	if hook := s.homeHook.Load(); hook != nil && *hook != nil {
		(*hook)(event)
	}
}
