package declared

import (
	"bytes"
	"iter"
)

// CaptureInput is one extraction result supplied to BuildCaptures. Raw is
// ignored when Present is false. Inputs correspond to Rule.Captures in order.
type CaptureInput struct {
	Present  bool
	Raw      []byte
	prepared *capturePreparation
}

type capturePreparation struct {
	capture *Capture
	match   MemberMatch
	present bool
	value   ConvertedValue
}

type capturedEntry struct {
	name      string
	present   bool
	normalize string
	value     ConvertedValue
}

// CapturedValue is one immutable snapshot returned while iterating Captures.
type CapturedValue struct {
	Name    string
	Present bool
	Value   ConvertedValue
}

// Captures is a rule's post-default converted capture set. Its methods return
// copies, so the set is immutable after BuildCaptures returns.
type Captures struct {
	entries []capturedEntry
}

// BuildCaptures converts extracted sources and applies defaults. sources must
// have one element per declared capture. memberMatch may be omitted (exact) or
// contain the declaration's one member-match mode.
func BuildCaptures(rule Rule, sources []CaptureInput, memberMatch ...MemberMatch) (Captures, error) {
	if len(sources) != len(rule.Captures) {
		return Captures{}, fail(CodeInvalid, "capture source count is value, want value")
	}
	if len(memberMatch) > 1 {
		return Captures{}, fail(CodeInvalid, "BuildCaptures accepts at most one member-match mode")
	}
	match, err := captureMemberMatch(memberMatch)
	if err != nil {
		return Captures{}, err
	}
	result := Captures{entries: make([]capturedEntry, len(rule.Captures))}
	for i := range rule.Captures {
		named := &rule.Captures[i]
		entry := capturedEntry{name: named.Name, normalize: named.Capture.Normalize}
		source := sources[i]
		var converted ConvertedValue
		present := false
		if prepared := source.prepared; prepared != nil && prepared.capture == &named.Capture && prepared.match == match {
			converted, present = prepared.value, prepared.present
		} else {
			converted, present, err = prepareCaptureValue(named.Capture, source, match)
			if err != nil {
				return Captures{}, atLocation(err, "captures", i)
			}
		}
		if !present {
			result.entries[i] = entry
			continue
		}
		entry.present = true
		entry.value = cloneConvertedValue(converted)
		result.entries[i] = entry
	}
	return result, nil
}

// PrepareCaptureInput converts one input for use by a later BuildCaptures call.
// The returned value borrows byte-backed source data and is read-only. BuildCaptures
// recognizes the returned input and snapshots the converted value without converting
// it again. capture must point into the Rule later passed to BuildCaptures.
func PrepareCaptureInput(capture *Capture, source CaptureInput, memberMatch ...MemberMatch) (CaptureInput, ConvertedValue, bool, error) {
	if capture == nil {
		return CaptureInput{}, ConvertedValue{}, false, fail(CodeInvalid, "capture is nil")
	}
	match, err := captureMemberMatch(memberMatch)
	if err != nil {
		return CaptureInput{}, ConvertedValue{}, false, err
	}
	value, present, err := prepareCaptureValue(*capture, source, match)
	if err != nil {
		return CaptureInput{}, ConvertedValue{}, false, err
	}
	source.prepared = &capturePreparation{capture: capture, match: match, present: present, value: value}
	return source, value, present, nil
}

func prepareCaptureValue(capture Capture, source CaptureInput, match MemberMatch) (ConvertedValue, bool, error) {
	if !source.Present {
		if capture.Default == nil {
			if !capture.Optional {
				return ConvertedValue{}, false, fail(CodeInvalid, "required capture is absent")
			}
			return ConvertedValue{}, false, nil
		}
		var err error
		source.Raw, err = defaultSourceBytes(*capture.Default, capture.Type)
		if err != nil {
			// A plain (untyped) decode error would lose the location, so give
			// it the generic validation failure first.
			if _, typed := err.(*Error); !typed {
				err = fail(CodeInvalid, "validation failed")
			}
			return ConvertedValue{}, false, atLocation(err, "default")
		}
	}
	converted, err := convertCaptureValue(capture, match, source.Raw, borrowedAdmissionConversion)
	if err != nil {
		return ConvertedValue{}, false, err
	}
	return converted, true, nil
}

func captureMemberMatch(memberMatch []MemberMatch) (MemberMatch, error) {
	if len(memberMatch) > 1 {
		return "", fail(CodeInvalid, "BuildCaptures accepts at most one member-match mode")
	}
	match := MemberMatchExact
	if len(memberMatch) == 1 && memberMatch[0] != "" {
		match = memberMatch[0]
	}
	if match != MemberMatchExact && match != MemberMatchCaseFold {
		return "", fail(CodeInvalid, "member-match mode is invalid")
	}
	return match, nil
}

// Len returns the number of declared captures, including absent captures.
func (captures Captures) Len() int { return len(captures.entries) }

// Get returns a converted value and whether the named capture is present.
func (captures Captures) Get(name string) (ConvertedValue, bool) {
	for _, entry := range captures.entries {
		if entry.name == name {
			return cloneConvertedValue(entry.value), entry.present
		}
	}
	return ConvertedValue{}, false
}

// All iterates every capture in declaration order, including absent captures.
func (captures Captures) All() iter.Seq[CapturedValue] {
	return func(yield func(CapturedValue) bool) {
		for _, entry := range captures.entries {
			if !yield(CapturedValue{Name: entry.name, Present: entry.present, Value: cloneConvertedValue(entry.value)}) {
				return
			}
		}
	}
}

func (captures Captures) find(name string) (capturedEntry, bool) {
	for _, entry := range captures.entries {
		if entry.name == name {
			entry.value = cloneConvertedValue(entry.value)
			return entry, true
		}
	}
	return capturedEntry{}, false
}

func cloneConvertedValue(value ConvertedValue) ConvertedValue {
	clone := value
	clone.Bytes = bytes.Clone(value.Bytes)
	clone.JSON = bytes.Clone(value.JSON)
	if value.Uint != nil {
		copy := *value.Uint
		clone.Uint = &copy
	}
	if value.Int != nil {
		copy := *value.Int
		clone.Int = &copy
	}
	if value.Bool != nil {
		copy := *value.Bool
		clone.Bool = &copy
	}
	return clone
}
