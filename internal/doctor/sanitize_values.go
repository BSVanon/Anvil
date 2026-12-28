package doctor

import (
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
)

func nonNegativeInteger(value any) (any, bool) {
	switch number := value.(type) {
	case int:
		return number, number >= 0
	case int32:
		return number, number >= 0
	case int64:
		return number, number >= 0
	case uint:
		return number, true
	case uint32:
		return number, true
	case uint64:
		return number, true
	case float64:
		return number, number >= 0 && number == math.Trunc(number) && number <= 1<<53
	default:
		return nil, false
	}
}

func nonNegativeNumber(value any) (any, bool) {
	if integer, ok := nonNegativeInteger(value); ok {
		return integer, true
	}
	number, ok := value.(float64)
	return number, ok && number >= 0 && !math.IsNaN(number) && !math.IsInf(number, 0)
}

func safeString(value string) (string, bool) {
	value = strings.TrimSpace(value)
	return value, value != "" && len(value) <= 128 && safeLabelPattern.MatchString(value)
}

func safeLogTemplate(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 200 || absPathPattern.MatchString(value) {
		return "", false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return value, true
}

func safeHost(value string) (string, bool) {
	value = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	if ip := net.ParseIP(value); ip != nil {
		return ip.String(), true
	}
	if value == "" || len(value) > 253 || strings.ContainsAny(value, "/@?#:") {
		return "", false
	}
	for _, label := range strings.Split(value, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
		for _, r := range label {
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
				return "", false
			}
		}
	}
	return value, true
}

// safeEndpoint deliberately discards scheme, userinfo, path, query, and
// fragment. Endpoint result fields carry only a normalized host and port.
func safeEndpoint(value string) (string, bool) {
	candidate := strings.TrimSpace(value)
	if !strings.Contains(candidate, "://") {
		candidate = "//" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	host, ok := safeHost(u.Hostname())
	if !ok {
		return "", false
	}
	port := u.Port()
	if port == "" {
		return host, true
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", false
	}
	return net.JoinHostPort(host, port), true
}

func safeIPArray(value any) ([]string, bool) {
	var raw []string
	switch items := value.(type) {
	case []string:
		raw = items
	case []any:
		raw = make([]string, len(items))
		for i, item := range items {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			raw[i] = text
		}
	default:
		return nil, false
	}
	result := make([]string, len(raw))
	for i, item := range raw {
		ip := net.ParseIP(item)
		if ip == nil {
			return nil, false
		}
		result[i] = ip.String()
	}
	return result, true
}
