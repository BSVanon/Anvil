package api

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
)

const (
	defaultSpentHandlerTimeout = 8 * time.Second
	maxSpentLimiterClients     = 10000
)

type spentChecker interface {
	CheckDetailed(context.Context, string) (spendwatch.DetailedResult, error)
}

type spentResponse struct {
	TxID              string           `json:"txid"`
	Vout              uint32           `json:"vout"`
	Status            string           `json:"status"`
	SpentBy           *spentByResponse `json:"spent_by,omitempty"`
	Source            string           `json:"source,omitempty"`
	ProvidersAgreeing int              `json:"providers_agreeing,omitempty"`
	Reason            string           `json:"reason,omitempty"`
	CheckedAt         string           `json:"checked_at"`
	Cached            bool             `json:"cached"`
}

type spentByResponse struct {
	TxID      string `json:"txid"`
	Vin       int    `json:"vin"`
	Confirmed bool   `json:"confirmed"`
}

func (s *Server) handleSpent(w http.ResponseWriter, r *http.Request) {
	txid := strings.ToLower(r.PathValue("txid"))
	raw, err := hex.DecodeString(txid)
	if err != nil || len(raw) != 32 {
		writeError(w, http.StatusBadRequest, "txid must be 64 hex characters")
		return
	}
	vout64, err := strconv.ParseUint(r.PathValue("vout"), 10, 32)
	if err != nil {
		writeError(w, http.StatusBadRequest, "vout must be an unsigned 32-bit integer")
		return
	}
	vout := uint32(vout64)
	if s.spentLimiter != nil {
		if retry, ok := s.spentLimiter.allow(r); !ok {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(retry.Seconds())), 10))
			writeJSON(w, http.StatusTooManyRequests, newSpentResponse(txid, vout, spendwatch.DetailedResult{
				Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonRateLimited, CheckedAt: time.Now().UTC(),
			}))
			return
		}
	}

	if s.spentChecker == nil {
		writeJSON(w, http.StatusOK, newSpentResponse(txid, vout, spendwatch.DetailedResult{
			Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonSourceNotFound, CheckedAt: time.Now().UTC(),
		}))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.spentTimeout)
	defer cancel()
	result, err := s.spentChecker.CheckDetailed(ctx, txid+"_"+strconv.FormatUint(vout64, 10))
	if errors.Is(err, spendwatch.ErrNoSuchOutput) {
		writeError(w, http.StatusNotFound, "no such output")
		return
	}
	if err != nil {
		result = spendwatch.DetailedResult{Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonSourceNotFound, CheckedAt: time.Now().UTC()}
	}
	writeJSON(w, http.StatusOK, newSpentResponse(txid, vout, result))
}

func newSpentResponse(txid string, vout uint32, result spendwatch.DetailedResult) spentResponse {
	resp := spentResponse{
		TxID: txid, Vout: vout, Status: result.Status, Source: string(result.Source),
		ProvidersAgreeing: result.ProvidersAgreeing, Reason: result.Reason,
		CheckedAt: result.CheckedAt.Format(time.RFC3339Nano), Cached: result.Cached,
	}
	if result.SpentBy != nil {
		resp.SpentBy = &spentByResponse{TxID: result.SpentBy.TxID, Vin: result.SpentBy.Vin, Confirmed: result.SpentBy.Confirmed}
	}
	return resp
}

type spentRouteLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*spentRouteBucket
	perSecond  float64
	burst      float64
	trustProxy bool
	trustHops  int
}

type spentRouteBucket struct {
	tokens float64
	seen   time.Time
}

func newSpentRouteLimiter(perMinute int, trustProxy bool, trustHops int) *spentRouteLimiter {
	if perMinute <= 0 {
		perMinute = 30
	}
	if trustHops < 1 {
		trustHops = 1
	}
	return &spentRouteLimiter{
		buckets: make(map[string]*spentRouteBucket), perSecond: float64(perMinute) / 60,
		burst: float64(perMinute), trustProxy: trustProxy, trustHops: trustHops,
	}
}

func (l *spentRouteLimiter) allow(r *http.Request) (time.Duration, bool) {
	key := rateLimitKey(clientIP(r, l.trustProxy, l.trustHops))
	factor := float64(requestLimitFactor(r))
	perSecond, burst := l.perSecond*factor, l.burst*factor
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= maxSpentLimiterClients {
			var oldestKey string
			var oldest time.Time
			for candidate, bucket := range l.buckets {
				if oldestKey == "" || bucket.seen.Before(oldest) {
					oldestKey, oldest = candidate, bucket.seen
				}
			}
			delete(l.buckets, oldestKey)
		}
		l.buckets[key] = &spentRouteBucket{tokens: burst - 1, seen: now}
		return 0, true
	}
	b.tokens = min(burst, b.tokens+now.Sub(b.seen).Seconds()*perSecond)
	b.seen = now
	if b.tokens >= 1 {
		b.tokens--
		return 0, true
	}
	return time.Duration(math.Ceil((1 - b.tokens) / perSecond * float64(time.Second))), false
}
