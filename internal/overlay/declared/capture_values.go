package declared

import (
	"bytes"
	"iter"
)

// CaptureInput is one extraction result supplied to BuildCaptures. Raw is
// ignored when Present is false. Inputs correspond to Rule.Captures in order.
type CaptureInput struct {
	Present bool
	Raw     []byte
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
	match := MemberMatchExact
	if len(memberMatch) == 1 && memberMatch[0] != "" {
		match = memberMatch[0]
	}
	if match != MemberMatchExact && match != MemberMatchCaseFold {
		return Captures{}, fail(CodeInvalid, "member-match mode is invalid")
	}
	result := Captures{entries: make([]capturedEntry, len(rule.Captures))}
	for i, named := range rule.Captures {
		entry := capturedEntry{name: named.Name, normalize: named.Capture.Normalize}
		source := sources[i]
		if !source.Present {
			if named.Capture.Default == nil {
				if !named.Capture.Optional {
					return Captures{}, atLocation(fail(CodeInvalid, "required capture is absent"), "captures", i)
				}
				result.entries[i] = entry
				continue
			}
			var err error
			source.Raw, err = defaultSourceBytes(*named.Capture.Default, named.Capture.Type)
			if err != nil {
				return Captures{}, atLocation(err, "captures", i, "default")
			}
		}
		converted, err := ConvertCaptureValue(named.Capture, match, source.Raw)
		if err != nil {
			return Captures{}, atLocation(err, "captures", i)
		}
		entry.present = true
		entry.value = cloneConvertedValue(converted)
		result.entries[i] = entry
	}
	return result, nil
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
