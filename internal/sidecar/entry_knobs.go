package sidecar

import "time"

// Optional entry limits. Each is omitted (0) for the built-in value, which is
// the fixed limit earlier releases used, so an entry that sets none behaves
// and serializes exactly as before. A set value must fall inside its bounds;
// the registry checks them when an entry is added, replaced or loaded.
const (
	minControlRate, maxControlRate         = 1, 1000
	minControlBurst, maxControlBurst       = 1, 10000
	minDecisionMillis, maxDecisionMillis   = 100, 30000
	minHealthInterval, maxHealthInterval   = 1, 3600
	minHealthTimeout, maxHealthTimeout     = 1, 60
	minLookupRequest, maxLookupRequest     = 1 << 10, 1 << 20
	minLookupResponse, maxLookupResponse   = 1 << 10, 4 << 20
	minLookupOutpoints, maxLookupOutpoints = 1, 10000
	minClientRatePerMin, maxClientRate     = 1, 600000
	minClientBurst, maxClientBurst         = 1, 1000
	defaultClientBurst                     = 10
)

func orDefault(value, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

func inBounds(value, low, high int) bool { return value == 0 || (value >= low && value <= high) }

func (e Entry) controlRate() int  { return orDefault(e.ControlRate, scopedRate) }
func (e Entry) controlBurst() int { return orDefault(e.ControlBurst, scopedBurst) }
func (e Entry) healthInterval() time.Duration {
	return time.Duration(orDefault(e.HealthIntervalSecs, int(probeInterval/time.Second))) * time.Second
}

// healthTimeout is the probe's limit: the set value, or the built-in 3 s
// unless the interval is shorter.
func (e Entry) healthTimeout() time.Duration {
	if e.HealthTimeoutSecs == 0 {
		return min(probeTimeout, e.healthInterval())
	}
	return time.Duration(e.HealthTimeoutSecs) * time.Second
}
func (e Entry) decisionDeadline() time.Duration {
	if e.DecisionTimeoutMillis == 0 {
		return decisionTimeout
	}
	return time.Duration(e.DecisionTimeoutMillis) * time.Millisecond
}
func (e Entry) lookupRequestLimit() int  { return orDefault(e.LookupRequestBytes, lookupRequestCap) }
func (e Entry) lookupResponseLimit() int { return orDefault(e.LookupResponseBytes, lookupResponseCap) }
func (e Entry) lookupOutpointLimit() int {
	return orDefault(e.LookupMaxOutpoints, maxDecisionOutpoints)
}

// ClientLimited reports whether the entry rate-limits forwards per client.
func (e Entry) ClientLimited() bool { return e.ClientRatePerMin != 0 }

func (e Entry) clientBurst() int { return orDefault(e.ClientBurst, defaultClientBurst) }

func (e Entry) validateKnobs() error {
	for _, bound := range []struct {
		value, low, high int
		message          string
	}{
		{e.ControlRate, minControlRate, maxControlRate, "invalid sidecar control rate"},
		{e.ControlBurst, minControlBurst, maxControlBurst, "invalid sidecar control burst"},
		{e.DecisionTimeoutMillis, minDecisionMillis, maxDecisionMillis, "invalid sidecar decision timeout"},
		{e.HealthIntervalSecs, minHealthInterval, maxHealthInterval, "invalid sidecar health interval"},
		{e.HealthTimeoutSecs, minHealthTimeout, maxHealthTimeout, "invalid sidecar health timeout"},
		{e.LookupRequestBytes, minLookupRequest, maxLookupRequest, "invalid sidecar lookup request limit"},
		{e.LookupResponseBytes, minLookupResponse, maxLookupResponse, "invalid sidecar lookup response limit"},
		{e.LookupMaxOutpoints, minLookupOutpoints, maxLookupOutpoints, "invalid sidecar lookup outpoint limit"},
		{e.ClientRatePerMin, minClientRatePerMin, maxClientRate, "invalid sidecar client rate"},
		{e.ClientBurst, minClientBurst, maxClientBurst, "invalid sidecar client burst"},
	} {
		if !inBounds(bound.value, bound.low, bound.high) {
			return &entryRefusal{bound.message}
		}
	}
	if e.healthTimeout() > e.healthInterval() {
		return &entryRefusal{"invalid sidecar health timeout: longer than the interval"}
	}
	if e.ClientBurst != 0 && e.ClientRatePerMin == 0 {
		return &entryRefusal{"client_burst is set only with client_rate_per_min"}
	}
	return nil
}
