package admission

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func (e *evaluation) matchRule(source uint32, ruleIndex int) (admittedMatch, bool, error) {
	if err := contextError(e.ctx); err != nil {
		return admittedMatch{}, false, err
	}
	rule := e.manager.declaration.Admission.Rules[ruleIndex]
	output := e.tx.Outputs[source]
	matchedScript, ok := matchScript([]byte(*output.LockingScript), rule.Script)
	if !ok {
		return admittedMatch{}, false, nil
	}
	if !satoshisMatch(output.Satoshis, rule.Satoshis) {
		return admittedMatch{}, false, nil
	}
	target, ok := e.resolveTarget(source, rule.Admit)
	if !ok {
		return admittedMatch{}, false, nil
	}
	inputs := make([]declared.CaptureInput, len(rule.Captures))
	states := make(map[string]captureState, len(rule.Captures))
	for i := range rule.Captures {
		named := &rule.Captures[i]
		input, depth, retention, valid := e.extractCapture(named.Name, named.Capture, source, target, matchedScript, states)
		if !valid {
			return admittedMatch{}, false, nil
		}
		prepared, value, present, err := declared.PrepareCaptureInput(&named.Capture, input, e.memberMatch())
		if err != nil {
			return admittedMatch{}, false, nil
		}
		inputs[i] = prepared
		if present {
			state := captureState{present: true, depth: depth}
			if !input.Present {
				state.retained, state.hasRetained = retainedBytes(value)
			} else if retention == retainSource {
				state.retained, state.hasRetained = input.Raw, true
			} else if retention == retainConverted {
				state.retained, state.hasRetained = retainedBytes(value)
			}
			states[named.Name] = state
		}
	}
	captures, err := declared.BuildCaptures(rule, inputs, e.memberMatch())
	if err != nil {
		return admittedMatch{}, false, nil
	}
	checksOK, err := e.runChecks(rule, matchedScript, captures)
	if err != nil || !checksOK {
		return admittedMatch{}, false, err
	}
	if !e.targetMatches(target, rule.Admit) {
		return admittedMatch{}, false, nil
	}
	if _, err := declared.IndexEntries(*e.manager.declaration, captures); err != nil {
		return admittedMatch{}, false, nil
	}
	return admittedMatch{target: target, source: source, rule: ruleIndex, captures: captures}, true, nil
}

type captureState struct {
	retained    []byte
	present     bool
	hasRetained bool
	depth       int
}

type retentionMode uint8

const (
	retainNone retentionMode = iota
	retainSource
	retainConverted
)

func (e *evaluation) memberMatch() declared.MemberMatch {
	match := e.manager.declaration.MemberMatch
	if match == "" {
		return declared.MemberMatchExact
	}
	return match
}

func satoshisMatch(value uint64, constraint *declared.Satoshis) bool {
	if constraint == nil {
		return true
	}
	if constraint.Eq != nil {
		return value == *constraint.Eq
	}
	return constraint.Min != nil && constraint.Max != nil && value >= *constraint.Min && value <= *constraint.Max
}

func (e *evaluation) resolveTarget(source uint32, admit declared.Admit) (uint32, bool) {
	target := int64(source)
	if admit.Output == "offset" {
		if admit.Offset == nil {
			return 0, false
		}
		target += int64(*admit.Offset)
	}
	if target < 0 || target >= int64(len(e.tx.Outputs)) {
		return 0, false
	}
	return uint32(target), true
}

func (e *evaluation) targetMatches(target uint32, admit declared.Admit) bool {
	output := e.tx.Outputs[target]
	if output == nil || output.LockingScript == nil || len(*output.LockingScript) > maxLockingScriptBytes {
		return false
	}
	script := []byte(*output.LockingScript)
	if admit.TargetNotOpReturn != nil && *admit.TargetNotOpReturn && opReturnFramed(script) {
		return false
	}
	if admit.TargetSpendable != nil && *admit.TargetSpendable && (len(script) == 0 || opReturnFramed(script)) {
		return false
	}
	return true
}

func (e *evaluation) extractCapture(
	name string,
	capture declared.Capture,
	sourceVout, targetVout uint32,
	script scriptMatch,
	states map[string]captureState,
) (declared.CaptureInput, int, retentionMode, bool) {
	from := capture.From
	switch {
	case from.Field != nil:
		index := normalizeIndex(*from.Field, len(script.fields))
		if index < 0 || index >= len(script.fields) {
			return declared.CaptureInput{}, 0, retainNone, false
		}
		return declared.CaptureInput{Present: true, Raw: script.fields[index]}, 0, retainSource, true
	case from.Slot != nil:
		value, exists := script.slots[*from.Slot]
		return declared.CaptureInput{Present: exists, Raw: value}, 0, retainSource, exists || capture.Optional
	case from.LockingKey != nil:
		return declared.CaptureInput{Present: true, Raw: script.lockingKey}, 0, retainSource, len(script.lockingKey) != 0
	case from.Satoshis != nil:
		raw, ok := numericSource(capture.Type, strconv.FormatUint(e.tx.Outputs[sourceVout].Satoshis, 10))
		return declared.CaptureInput{Present: ok, Raw: raw}, 0, retainNone, ok
	case from.Script != nil:
		return declared.CaptureInput{Present: true, Raw: []byte(*e.tx.Outputs[sourceVout].LockingScript)}, 0, retainSource, true
	case from.AdmitIndex != nil:
		raw, ok := numericSource(capture.Type, strconv.FormatUint(uint64(targetVout), 10))
		return declared.CaptureInput{Present: ok, Raw: raw}, 0, retainNone, ok
	case from.Literal != nil:
		if from.Literal.String != nil {
			return declared.CaptureInput{Present: true, Raw: []byte(*from.Literal.String)}, 0, retainSource, true
		}
		if from.Literal.Number != nil {
			raw, ok := numericSource(capture.Type, from.Literal.Number.String())
			return declared.CaptureInput{Present: ok, Raw: raw}, 0, retainNone, ok
		}
		return declared.CaptureInput{}, 0, retainNone, false
	case from.Capture != nil:
		state, exists := states[*from.Capture]
		if !exists || !state.present {
			return declared.CaptureInput{Present: false}, state.depth, retainNone, capture.Optional
		}
		if !state.hasRetained {
			return declared.CaptureInput{}, state.depth, retainNone, false
		}
		return applyCaptureOperator(name, capture, state.retained, state.depth, e.memberMatch())
	default:
		return declared.CaptureInput{}, 0, retainNone, false
	}
}

func applyCaptureOperator(name string, capture declared.Capture, source []byte, depth int, memberMatch declared.MemberMatch) (declared.CaptureInput, int, retentionMode, bool) {
	from := capture.From
	switch {
	case from.Range != nil:
		rangeValue := *from.Range
		if len(rangeValue) != 2 || rangeValue[0] < 0 || rangeValue[1] < rangeValue[0] || rangeValue[1] > len(source) {
			return absentOperator(capture, depth)
		}
		return declared.CaptureInput{Present: true, Raw: source[rangeValue[0]:rangeValue[1]]}, depth, retainSource, true
	case from.Delimited != nil:
		value, ok := delimit(source, *from.Delimited)
		if !ok {
			return absentOperator(capture, depth)
		}
		return declared.CaptureInput{Present: true, Raw: value}, depth, retainSource, true
	case from.NestedTemplate != nil:
		if depth >= 2 {
			return declared.CaptureInput{}, depth, retainNone, false
		}
		slots, ok := matchTemplate(source, *from.NestedTemplate, true)
		if !ok {
			return absentOperator(capture, depth+1)
		}
		value, exists := slots[name]
		if !exists {
			return declared.CaptureInput{}, depth + 1, retainNone, false
		}
		return declared.CaptureInput{Present: true, Raw: value}, depth + 1, retainSource, true
	case from.JSONPath != nil:
		value, present, malformed, numeric := selectJSONPath(source, *from.JSONPath, capture.Type, capture.Optional, memberMatch)
		if malformed {
			return declared.CaptureInput{}, depth, retainNone, false
		}
		if !present {
			return absentOperator(capture, depth)
		}
		if numeric {
			var ok bool
			value, ok = numericSource(capture.Type, string(value))
			if !ok {
				return declared.CaptureInput{}, depth, retainNone, false
			}
		}
		retention := retainSource
		if numeric {
			retention = retainNone
		} else if capture.Type == "json" || capture.Type == "json_any" {
			retention = retainConverted
		}
		return declared.CaptureInput{Present: true, Raw: value}, depth, retention, true
	default:
		return declared.CaptureInput{}, depth, retainNone, false
	}
}

func absentOperator(capture declared.Capture, depth int) (declared.CaptureInput, int, retentionMode, bool) {
	return declared.CaptureInput{Present: false}, depth, retainNone, capture.Optional
}

func retainedBytes(value declared.ConvertedValue) ([]byte, bool) {
	switch value.Type {
	case "bytes", "pubkey", "hex":
		return value.Bytes, true
	case "utf8", "https_url", "p2pkh_address", "uint_text":
		return []byte(value.Text), true
	case "json", "json_any", "typed_record", "wallet_protocol", "certificate":
		return value.JSON, true
	default:
		return nil, false
	}
}

func numericSource(typ, text string) ([]byte, bool) {
	switch typ {
	case "int", "uint_string", "uint_text":
		return []byte(text), true
	case "uint_le", "varint":
		value, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return nil, false
		}
		if typ == "varint" {
			return encodeCompactSize(value), true
		}
		var encoded [8]byte
		binary.LittleEndian.PutUint64(encoded[:], value)
		width := 8
		for width > 1 && encoded[width-1] == 0 {
			width--
		}
		return encoded[:width], true
	default:
		return []byte(text), true
	}
}

func encodeCompactSize(value uint64) []byte {
	switch {
	case value < 0xfd:
		return []byte{byte(value)}
	case value <= 0xffff:
		out := []byte{0xfd, 0, 0}
		binary.LittleEndian.PutUint16(out[1:], uint16(value))
		return out
	case value <= 0xffffffff:
		out := []byte{0xfe, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(out[1:], uint32(value))
		return out
	default:
		out := []byte{0xff, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint64(out[1:], value)
		return out
	}
}

func delimit(source []byte, form declared.DelimitedCapture) ([]byte, bool) {
	limit := len(source)
	if form.MaxScan < uint64(limit) {
		limit = int(form.MaxScan)
	}
	source = source[:limit]
	if form.Search == "hex_text" {
		text := hex.EncodeToString(source)
		start := strings.Index(text, form.StartHex)
		if start < 0 {
			return nil, false
		}
		endRelative := strings.Index(text[start:], form.EndHex)
		if endRelative < 0 {
			return nil, false
		}
		end := start + endRelative + len(form.EndHex)
		if (end-start)%2 != 0 {
			return nil, false
		}
		decoded, err := hex.DecodeString(text[start:end])
		return decoded, err == nil
	}
	startMarker, err := hex.DecodeString(form.StartHex)
	if err != nil {
		return nil, false
	}
	endMarker, err := hex.DecodeString(form.EndHex)
	if err != nil {
		return nil, false
	}
	start := bytes.Index(source, startMarker)
	if start < 0 {
		return nil, false
	}
	endRelative := bytes.Index(source[start:], endMarker)
	if endRelative < 0 {
		return nil, false
	}
	end := start + endRelative + len(endMarker)
	return source[start:end], true
}

func normalizeIndex(index, count int) int {
	if index < 0 {
		return count + index
	}
	return index
}
