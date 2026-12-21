package updatepolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	DesiredFileName = "updates.desired.json"
	MaxDesiredSize  = 4 << 10
	MaxDelaySeconds = int64(720 * time.Hour / time.Second)
	MaxGeneration   = uint64(1 << 53)

	ReasonValid            = "desired_valid"
	ReasonMissing          = "desired_missing"
	ReasonUnsafe           = "desired_unsafe"
	ReasonInvalid          = "desired_invalid"
	ReasonUnitUnrecognized = "unit_unrecognized"
)

var ErrUnsupportedSystem = errors.New("unsupported on this system")

type Desired struct {
	Enabled      bool   `json:"enabled"`
	DelaySeconds int64  `json:"delay_seconds"`
	Generation   uint64 `json:"generation"`
	UpdatedAt    int64  `json:"updated_at"`
}

type Effective struct {
	Enabled       bool   `json:"enabled"`
	DelaySeconds  int64  `json:"delay_seconds"`
	Generation    uint64 `json:"generation"`
	SourceService string `json:"source_service"`
}

type Observed struct {
	CheckedAt           int64             `json:"checked_at"`
	Effective           Effective         `json:"effective"`
	PerService          map[string]string `json:"per_service"`
	Outcome             string            `json:"outcome"`
	RunningVersion      string            `json:"running_version"`
	LatestVersion       string            `json:"latest_version,omitempty"`
	DiscoveryIncomplete bool              `json:"discovery_incomplete,omitempty"`
	DiscoveryBound      string            `json:"discovery_bound,omitempty"`
	Result              string            `json:"result,omitempty"`
	EligibleAt          string            `json:"eligible_at,omitempty"`
	Message             string            `json:"message,omitempty"`
}

type Status struct {
	Desired               *Desired  `json:"desired"`
	DesiredReason         string    `json:"desired_reason,omitempty"`
	Observed              *Observed `json:"observed"`
	ObservedReason        string    `json:"observed_reason,omitempty"`
	EffectiveFromThisNode bool      `json:"effective_from_this_node"`
	TimerInstalled        bool      `json:"timer_installed"`
	// UnitReason is root's fixed reason when DesiredReason is
	// unit_unrecognized; it is absent otherwise.
	UnitReason string `json:"unit_reason,omitempty"`
	Advice     string `json:"advice,omitempty"`
}

var allowedOutcomes = map[string]struct{}{
	"disabled": {}, "up_to_date": {}, "waiting_delay": {}, "upgraded": {},
	"lock_busy": {}, "no_trusted_key": {}, "resolve_failed": {},
	"verify_failed": {}, "install_failed": {}, "desired_missing": {},
	"desired_unsafe": {}, "desired_invalid": {}, "unit_unrecognized": {},
}

func ValidateDesired(d Desired, now time.Time) error {
	if d.DelaySeconds < 0 || d.DelaySeconds > MaxDelaySeconds {
		return errors.New("delay_seconds is outside the allowed range")
	}
	if d.UpdatedAt < 0 {
		return errors.New("updated_at is negative")
	}
	if d.UpdatedAt > now.Unix()+300 {
		return errors.New("updated_at is too far in the future")
	}
	if d.Generation > MaxGeneration {
		return errors.New("generation is outside the exact JSON integer range")
	}
	return nil
}

// errParseDesired reports text that is not parseable JSON at all, such as a
// file cut off after its opening brace.
var errParseDesired = errors.New("desired state is not parseable JSON (parse error)")

func ParseDesired(raw []byte, now time.Time) (Desired, error) {
	var result Desired
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return result, errors.New("desired state is not one JSON object")
	}
	seen := make(map[string]bool, 4)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return result, errParseDesired
		}
		key, ok := keyToken.(string)
		if !ok {
			return result, errors.New("desired state has an invalid field name")
		}
		if seen[key] {
			return result, errors.New("desired state has a duplicate field")
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return result, errParseDesired
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return result, errors.New("desired state has an invalid field value")
		}
		switch key {
		case "enabled":
			err = json.Unmarshal(value, &result.Enabled)
		case "delay_seconds":
			err = json.Unmarshal(value, &result.DelaySeconds)
		case "generation":
			err = json.Unmarshal(value, &result.Generation)
		case "updated_at":
			err = json.Unmarshal(value, &result.UpdatedAt)
		default:
			return result, errors.New("desired state has an unknown field")
		}
		if err != nil {
			return result, errors.New("desired state has an invalid field value")
		}
	}
	if _, err := decoder.Token(); err != nil {
		return result, errors.New("desired state object is incomplete")
	}
	if len(seen) != 4 {
		return result, errors.New("desired state is missing a field")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return result, errors.New("desired state has trailing data")
	}
	if err := ValidateDesired(result, now); err != nil {
		return Desired{}, err
	}
	return result, nil
}

func ParseObserved(raw []byte) (Observed, error) {
	var observed Observed
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&observed); err != nil {
		return observed, errors.New("observed state is invalid")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return Observed{}, errors.New("observed state has trailing data")
	}
	if _, ok := allowedOutcomes[observed.Outcome]; !ok || observed.PerService == nil {
		return Observed{}, fmt.Errorf("observed state has an invalid outcome")
	}
	if err := observed.validateDetail(); err != nil {
		return Observed{}, err
	}
	return observed, nil
}
