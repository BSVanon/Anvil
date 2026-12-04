package api

import (
	"context"
	"net/http"
)

type rateAdmissionContextKey struct{}

func withRateAdmission(r *http.Request, limiter *RateLimiter) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), rateAdmissionContextKey{}, limiter))
}

func hasRateAdmission(r *http.Request, limiter *RateLimiter) bool {
	admitted, _ := r.Context().Value(rateAdmissionContextKey{}).(*RateLimiter)
	return admitted == limiter
}
