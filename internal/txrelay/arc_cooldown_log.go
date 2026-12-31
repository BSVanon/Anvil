package txrelay

import (
	"net/http"
	"strconv"
	"strings"
)

func cooldownLogHTTPStatus(reason string) string {
	code, ok := strings.CutPrefix(reason, cooldownHTTPReason+" ")
	if !ok {
		return cooldownUnknown
	}
	status, err := strconv.Atoi(code)
	if err != nil {
		return cooldownUnknown
	}
	switch status {
	case http.StatusTooManyRequests:
		return "429"
	case http.StatusInternalServerError:
		return "500"
	case http.StatusBadGateway:
		return "502"
	case http.StatusServiceUnavailable:
		return "503"
	case http.StatusGatewayTimeout:
		return "504"
	}
	if status >= 500 && status <= 599 {
		return "5xx"
	}
	return cooldownUnknown
}
