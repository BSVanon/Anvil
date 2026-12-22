package sidecar

import (
	"context"
	"net/http"
)

type neutralUpstreamFailuresKey struct{}

// WithNeutralUpstreamFailures hides local worker failures on a scoped node.
func WithNeutralUpstreamFailures(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), neutralUpstreamFailuresKey{}, true))
}

func hidesUpstreamFailures(req *http.Request) bool {
	return req.Context().Value(neutralUpstreamFailuresKey{}) == true
}

func neutralUpstreamFailure(req *http.Request, failure *Failure) *Failure {
	if failure != nil && hidesUpstreamFailures(req) {
		switch failure.Code {
		case "ERR_SIDECAR_UNAVAILABLE", "ERR_SIDECAR_TIMEOUT":
			return &Failure{Status: http.StatusNotFound}
		}
	}
	return failure
}
