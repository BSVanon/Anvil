package sidecar

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const HeaderName = HeaderPrefix + "Name"

// A request ID stays remembered until its timestamp can no longer pass the
// skew check: the later of the arrival time and the stamp, plus the skew, plus
// a second. Times keep their sub-second part for the comparison.
const replaySlack = time.Second
const maxRequestIDs = 10000

var requestIDPattern = regexp.MustCompile(`^[0-9A-Fa-f]{16,64}$`)

type RequestFields struct {
	Method     string
	Path       string // Escaped path on the wire, without the query.
	RawQuery   string
	Name       string
	Timestamp  int64
	RequestID  string
	BodySHA256 [sha256.Size]byte
}

// SignRequest uses the stored hex text of the side-car secret as the HMAC key.
func SignRequest(secret string, fields RequestFields) string {
	digest := requestMAC(secret, fields)
	if digest == nil {
		return ""
	}
	return "v1=" + hex.EncodeToString(digest)
}

func requestMAC(secret string, fields RequestFields) []byte {
	return requestMACWithHeaders(secret, fields, "anvil-sidecar-request/v1", nil)
}

func requestMACWithHeaders(secret string, fields RequestFields, version string, headers []string) []byte {
	if !singleLine(fields.Method, fields.Path, fields.RawQuery, fields.Name, fields.RequestID) ||
		!requestIDPattern.MatchString(fields.RequestID) || secret == "" {
		return nil
	}
	parts := []string{
		version, fields.Method, fields.Path, fields.RawQuery,
		fields.Name, strconv.FormatInt(fields.Timestamp, 10), fields.RequestID,
		hex.EncodeToString(fields.BodySHA256[:]),
	}
	canonical := strings.Join(append(parts, headers...), "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	return mac.Sum(nil)
}

// VerifyRequest checks the signature and timestamp. The control listener
// also resolves the named entry and enforces request-ID replay protection.
func VerifyRequest(secret string, fields RequestFields, signature string, now time.Time) bool {
	if len(signature) != 3+sha256.Size*2 || !strings.HasPrefix(signature, "v1=") ||
		fields.Timestamp < now.Add(-DefaultMaxSkew).Unix() ||
		fields.Timestamp > now.Add(DefaultMaxSkew).Unix() {
		return false
	}
	digest, err := hex.DecodeString(signature[3:])
	return err == nil && hmac.Equal(requestMAC(secret, fields), digest)
}

type requestID struct {
	id    string
	until time.Time
}

// replayCache is accessed under Control.mu. Successful uses are ordered
// oldest first. Fail closed at capacity until the least recent ID expires.
type replayCache struct {
	ids   map[string]struct{}
	order list.List
}

func (c *replayCache) add(id string, now, stamp time.Time) bool {
	if !c.available(id, now) {
		return false
	}
	c.record(id, now, stamp)
	return true
}

func (c *replayCache) available(id string, now time.Time) bool {
	for front := c.order.Front(); front != nil; front = c.order.Front() {
		record := front.Value.(requestID)
		if now.Before(record.until) {
			break
		}
		delete(c.ids, record.id)
		c.order.Remove(front)
	}
	_, exists := c.ids[strings.ToLower(id)]
	return !exists && len(c.ids) < maxRequestIDs
}

func (c *replayCache) record(id string, now, stamp time.Time) {
	id = strings.ToLower(id)
	// Expiry is checked from the oldest entry, so an entry whose stamp leads
	// the clock can outlive later ones: memory only, never a missed replay.
	until := now
	if stamp.After(until) {
		until = stamp
	}
	c.order.PushBack(requestID{id, until.Add(DefaultMaxSkew + replaySlack)})
	c.ids[id] = struct{}{}
}

func requestHeader(r *http.Request, key string) string {
	values := r.Header.Values(key)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func (c *Control) authenticate(r *http.Request, body []byte, now time.Time) (Entry, context.Context, bool) {
	fields, ok := controlRequestFields(r)
	if !ok {
		return Entry{}, nil, false
	}
	fields.BodySHA256 = sha256.Sum256(body)
	signature := requestHeader(r, HeaderSignature)
	if !namePattern.MatchString(fields.Name) {
		return Entry{}, nil, false
	}
	c.registry.mu.RLock()
	defer c.registry.mu.RUnlock()
	svc := c.registry.services[fields.Name]
	var secret string
	var found bool
	if svc != nil {
		secret, found = c.registry.secrets.snapshotSecret(svc.entry)
	}
	if !found {
		secret = strings.Repeat("0", 64)
	}
	if !VerifyRequest(secret, fields, signature, now) || !found || svc == nil || svc.blocked {
		return Entry{}, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.requestReplayCache(fields.Name).add(fields.RequestID, now, time.Unix(fields.Timestamp, 0)) {
		return Entry{}, nil, false
	}
	return svc.entry, svc.generation, true
}

func controlRequestFields(r *http.Request) (RequestFields, bool) {
	timestamp := requestHeader(r, HeaderTimestamp)
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || strconv.FormatInt(ts, 10) != timestamp {
		return RequestFields{}, false
	}
	return RequestFields{
		Method: r.Method, Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery,
		Name: requestHeader(r, HeaderName), Timestamp: ts, RequestID: requestHeader(r, HeaderRequestID),
	}, true
}

// requestReplayCache shares IDs between scoped calls and the event feed.
// Caller holds Control.mu while checking and recording IDs.
func (c *Control) requestReplayCache(name string) *replayCache {
	cache := c.replays[name]
	if cache == nil {
		cache = &replayCache{ids: make(map[string]struct{})}
		c.replays[name] = cache
	}
	return cache
}

func readControlBody(w http.ResponseWriter, r *http.Request, maxBody int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	// Let MaxBytesReader tell the server to close the connection when an
	// oversized body leaves unread bytes behind the audit writer.
	if wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
		w = wrapper.Unwrap()
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	return io.ReadAll(r.Body)
}
