package refusallog

import (
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
	"github.com/BSVanon/Anvil/internal/logaddr"
)

func TestLog_DefaultLogsNoClientAddress(t *testing.T) {
	logaddr.SetMode(logaddr.Off)
	logger, recs := captureLogger()
	l := New(time.Minute, logger)
	logSubmitRefusal(l, testRequest("198.51.100.9:4242", map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Real-IP": "203.0.113.6"}),
		http.StatusServiceUnavailable, ReasonBusy)
	attrs := attrMap((*recs)[0])
	for _, k := range []string{"remote_addr", "x_forwarded_for", "x_real_ip"} {
		if _, has := attrs[k]; has {
			t.Errorf("%s logged under the default setting: %v", k, attrs)
		}
	}
	if attrs["reason"] != string(ReasonBusy) || attrs["route"] != "/submit" {
		t.Errorf("refusal line lost its reason/route: %v", attrs)
	}
}

func TestLog_NoAddressRequestUsesFixedRouteAndNoRemoteAddress(t *testing.T) {
	logaddr.SetMode(logaddr.Full)
	t.Cleanup(func() { logaddr.SetMode(logaddr.Off) })
	logger, recs := captureLogger()
	l := New(time.Minute, logger)
	request := testRequest("192.0.2.1:0", nil)
	request.URL.Path = "/private/inner/path"
	request = clientkey.WithoutClientAddress(request)
	l.Log(request, http.StatusServiceUnavailable, ReasonBusy)

	attrs := attrMap((*recs)[0])
	if attrs["route"] != "ohttp_inner" {
		t.Fatalf("route = %q, want fixed OHTTP label", attrs["route"])
	}
	if _, ok := attrs["remote_addr"]; ok {
		t.Fatalf("no-address refusal logged sentinel: %v", attrs)
	}
	for _, value := range attrs {
		if value == "/private/inner/path" || value == "192.0.2.1:0" {
			t.Fatalf("no-address refusal leaked inner request data: %v", attrs)
		}
	}
}

func TestLog_PrefixTruncatesEveryAddress(t *testing.T) {
	logaddr.SetMode(logaddr.Prefix)
	t.Cleanup(func() { logaddr.SetMode(logaddr.Off) })
	logger, recs := captureLogger()
	l := New(time.Minute, logger)
	l.Log(testRequest("198.51.100.9:4242", map[string]string{"X-Forwarded-For": "2001:db8:1234:5678::9"}),
		http.StatusServiceUnavailable, ReasonBusy)
	attrs := attrMap((*recs)[0])
	if attrs["remote_addr"] != "198.51.100.0/24" || attrs["x_forwarded_for"] != "2001:db8:1234::/48" {
		t.Errorf("prefix mode attrs = %v", attrs)
	}
}
