package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

// maxPushOwnerBody bounds a device route's JSON body.
const maxPushOwnerBody = 16 << 10

// The device routes, behind the same BRC-31 middleware as the messagebox. The
// owner is the authenticated identity; there is no operator-token fallback.
// The paths and answer shapes follow the reference message-box server's
// POST /registerDevice and GET /devices. unregisterDevice is Anvil's addition.
func (s *Server) registerPushOwnerRoutes(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "POST /registerDevice", http.HandlerFunc(s.handleRegisterDevice))
	s.registerBRC31Route(sub, "POST /unregisterDevice", http.HandlerFunc(s.handleUnregisterDevice))
	s.registerBRC31Route(sub, "GET /devices", http.HandlerFunc(s.handleListDevices))
}

func (s *Server) mountPushOwnerRoutes(wrapped http.Handler) {
	s.mux.Handle("/registerDevice", wrapped)
	s.mux.Handle("/unregisterDevice", wrapped)
	s.mux.Handle("/devices", wrapped)
}

// pushOwner returns the hub and the authenticated owner, or writes the refusal.
func (s *Server) pushOwner(w http.ResponseWriter, r *http.Request) (*push.Hub, string, bool) {
	hub := s.pushHub()
	if hub == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_PUSH_DISABLED", "Web push is not enabled on this node.")
		return nil, "", false
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
		return nil, "", false
	}
	return hub, hex.EncodeToString(identity.Compressed()), true
}

func decodePushJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPushOwnerBody+1))
	if err != nil || len(raw) > maxPushOwnerBody {
		writeInvalidDevice(w)
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil {
		writeInvalidDevice(w)
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeInvalidDevice(w)
		return false
	}
	return true
}

func writeInvalidDevice(w http.ResponseWriter) {
	writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_DEVICE", "The device registration is not valid.")
}

// registerDeviceRequest is the canon body with the web form: a web device
// sends a standard PushSubscription in place of fcmToken, a scope (exactly one
// of messageBox and queue) and optionally its own VAPID key pair.
type registerDeviceRequest struct {
	DeviceID     string `json:"deviceId"`
	Platform     string `json:"platform"`
	FCMToken     string `json:"fcmToken"`
	Subscription *struct {
		Endpoint       string          `json:"endpoint"`
		ExpirationTime json.RawMessage `json:"expirationTime"`
		Keys           struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	} `json:"subscription"`
	MessageBox string `json:"messageBox"`
	Queue      string `json:"queue"`
	VAPID      *struct {
		PrivateKey string `json:"privateKey"`
		PublicKey  string `json:"publicKey"`
	} `json:"vapid"`
}

func (s *Server) handleRegisterDevice(w http.ResponseWriter, r *http.Request) {
	hub, owner, ok := s.pushOwner(w, r)
	if !ok {
		return
	}
	var req registerDeviceRequest
	if !decodePushJSON(w, r, &req) {
		return
	}
	if req.Platform != "web" {
		writeCodedError(w, http.StatusBadRequest, "ERR_PLATFORM_UNSUPPORTED", "Only the web platform is supported on this node.")
		return
	}
	if !s.senderCertificateAllowed(r.Context(), owner) {
		writeCodedError(w, http.StatusForbidden, "ERR_SENDER_CERTIFICATE_REQUIRED", "A valid sender certificate is required.")
		return
	}
	// The owner must be homed here: pushes follow this node's messagebox.
	if res, err := s.homeResolverOrDefault().Resolve(owner); err == nil && res.State == messaging.Elsewhere {
		writeCodedError(w, http.StatusConflict, "ERR_OWNER_NOT_HOMED", "The owner's messagebox is homed on another node.")
		return
	}
	sub, valid := s.pushSubscriptionFrom(w, owner, &req)
	if !valid {
		return
	}
	if err := hub.Store().Put(sub); err != nil {
		s.writePushError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "deviceId": sub.DeviceID, "message": "Device registered."})
}

// pushSubscriptionFrom checks the request's shape and scope and builds the
// subscription, or writes the refusal.
func (s *Server) pushSubscriptionFrom(w http.ResponseWriter, owner string, req *registerDeviceRequest) (push.Subscription, bool) {
	sub := push.Subscription{Owner: owner, DeviceID: req.DeviceID}
	if req.Subscription == nil || req.FCMToken != "" || (req.MessageBox == "") == (req.Queue == "") ||
		!push.CheckSubscriptionKeys(req.Subscription.Keys.P256dh, req.Subscription.Keys.Auth) {
		writeInvalidDevice(w)
		return sub, false
	}
	if _, err := push.CheckEndpoint(req.Subscription.Endpoint); err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PUSH_ENDPOINT_REFUSED", "The push endpoint is not allowed: it must be a public https URL.")
		return sub, false
	}
	sub.Endpoint = req.Subscription.Endpoint
	if req.Queue != "" {
		if !s.ownsQueue(w, owner, req.Queue) {
			return sub, false
		}
		sub.Scope = push.Scope{Kind: push.ScopeQueue, Name: req.Queue}
	} else {
		sub.Scope = push.Scope{Kind: push.ScopeMessageBox, Name: req.MessageBox}
	}
	if req.VAPID != nil {
		sub.VAPIDPrivate, sub.VAPIDPublic = req.VAPID.PrivateKey, req.VAPID.PublicKey
		if sub.VAPIDPrivate == "" || sub.VAPIDPublic == "" {
			writeCodedError(w, http.StatusBadRequest, "ERR_VAPID_KEY_MISMATCH", "The VAPID public key does not match the private key.")
			return sub, false
		}
	}
	return sub, true
}

// ownsQueue reports whether the owner holds a live queue with that ID, or
// writes the refusal.
func (s *Server) ownsQueue(w http.ResponseWriter, owner, id string) bool {
	store := s.queueStore()
	if store == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return false
	}
	views, err := store.List(owner)
	if err == nil {
		for _, v := range views {
			if v.ID == id && v.RevokedAt == 0 && !v.Expired {
				return true
			}
		}
	}
	writeCodedError(w, http.StatusNotFound, "ERR_QUEUE_NOT_FOUND", "No live queue with that ID belongs to this identity.")
	return false
}

func (s *Server) writePushError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, push.ErrKeyMismatch):
		writeCodedError(w, http.StatusBadRequest, "ERR_VAPID_KEY_MISMATCH", "The VAPID public key does not match the private key.")
	case errors.Is(err, push.ErrOwnerLimit):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_DEVICE_LIMIT", "This identity has reached its device limit.")
	case errors.Is(err, push.ErrStoreLimit):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_PUSH_STORE_FULL", "This node holds the most push subscriptions it allows.")
	case errors.Is(err, push.ErrInvalid):
		writeInvalidDevice(w)
	default:
		s.logger.Error("push request failed")
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The push request could not be completed.")
	}
}

func (s *Server) handleUnregisterDevice(w http.ResponseWriter, r *http.Request) {
	hub, owner, ok := s.pushOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		DeviceID string `json:"deviceId"`
	}
	if !decodePushJSON(w, r, &req) {
		return
	}
	removed, err := hub.Store().Delete(owner, req.DeviceID)
	if err != nil {
		s.writePushError(w, err)
		return
	}
	if !removed {
		writeCodedError(w, http.StatusNotFound, "ERR_DEVICE_NOT_FOUND", "No device with that ID belongs to this identity.")
		return
	}
	hub.Forget(owner, req.DeviceID)
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "deviceId": req.DeviceID, "message": "Device unregistered."})
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	hub, owner, ok := s.pushOwner(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "devices": hub.Store().List(owner)})
}
