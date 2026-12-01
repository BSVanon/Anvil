package declared

var captureTypes = map[string]struct{}{
	"bytes": {}, "utf8": {}, "hex": {}, "pubkey": {},
	"uint_le": {}, "varint": {}, "uint_string": {}, "uint_text": {}, "int": {},
	"json": {}, "json_any": {}, "typed_record": {}, "https_url": {}, "p2pkh_address": {},
	"wallet_protocol": {}, "certificate": {},
}

func validateCaptures(ctx validationContext, set CaptureSet, script scriptInfo, admit Admit, memberMatch MemberMatch) (captures map[string]captureInfo, err error) {
	captures = make(map[string]captureInfo, len(set))
	for i := range set {
		named := &set[i]
		captureCtx := ctx.at(i)
		if !captureNameRE.MatchString(named.Name) {
			return nil, captureCtx.fail(CodeInvalid, "capture name %q is invalid", named.Name)
		}
		if _, duplicate := captures[named.Name]; duplicate {
			return nil, captureCtx.fail(CodeInvalid, "capture name %q is duplicated", named.Name)
		}
		if _, valid := captureTypes[named.Capture.Type]; !valid {
			return nil, captureCtx.at("type").fail(CodeInvalid, "capture %q has unknown type %q", named.Name, named.Capture.Type)
		}
		if named.Capture.Normalize == "" {
			named.Capture.Normalize = "none"
		}
		if !validNormalize(named.Capture.Normalize) || (named.Capture.Normalize != "none" && named.Capture.Type != "utf8") {
			return nil, captureCtx.at("normalize").fail(CodeInvalid, "capture %q normalize requires utf8 and a supported mode", named.Name)
		}
		if err := validateTypedRecordFields(captureCtx, named.Name, named.Capture); err != nil {
			return nil, err
		}
		if err := validateLeadingZeros(captureCtx, named.Name, named.Capture); err != nil {
			return nil, err
		}
		if named.Capture.Default != nil {
			if !named.Capture.Optional {
				return nil, captureCtx.at("default").fail(CodeInvalid, "capture %q default requires optional=true", named.Name)
			}
			if err := validateTypedLiteral(captureCtx.at("default"), *named.Capture.Default, named.Capture.Type, "capture default"); err != nil {
				return nil, err
			}
			if err := validateDefaultConversion(captureCtx.at("default"), *named.Capture.Default, named.Capture, memberMatch); err != nil {
				return nil, err
			}
		}
		length, byteSource, sourceKind, err := validateCaptureSource(captureCtx.at("from"), named.Name, named.Capture.From, captures, script, admit)
		if err != nil {
			return nil, err
		}
		length, err = applyCaptureLength(captureCtx, named.Name, named.Capture, length, byteSource)
		if err != nil {
			return nil, err
		}
		if err := validateCaptureType(captureCtx.at("type"), named.Name, named.Capture.Type, sourceKind, length); err != nil {
			return nil, err
		}
		if named.Capture.From.Literal != nil && named.Capture.From.Literal.Number != nil {
			if err := validateNumberForType(captureCtx.at("from", "literal"), *named.Capture.From.Literal.Number, named.Capture.Type); err != nil {
				return nil, captureCtx.at("from", "literal").fail(errorCode(err), "capture %q literal: %v", named.Name, messageOf(err))
			}
		}
		nestedDepth := 0
		if named.Capture.From.Capture != nil {
			nestedDepth = captures[*named.Capture.From.Capture].nestedDepth
			if named.Capture.From.NestedTemplate != nil {
				nestedDepth++
				if nestedDepth > maxNestedTemplateChain {
					return nil, captureCtx.at("from", "nested_template").fail(CodeCapExceeded, "nested_template chain cap is %d", maxNestedTemplateChain)
				}
			}
		}
		captures[named.Name] = captureInfo{
			typ:         named.Capture.Type,
			optional:    named.Capture.Optional,
			length:      resultLength(named.Capture.Type, length),
			normalize:   named.Capture.Normalize,
			nestedDepth: nestedDepth,
		}
	}
	return captures, nil
}

func validateCaptureSource(ctx validationContext, name string, source CaptureSource, earlier map[string]captureInfo, script scriptInfo, admit Admit) (lengthRange, bool, string, error) {
	forms := 0
	if source.Field != nil {
		forms++
	}
	if source.Slot != nil {
		forms++
	}
	if source.LockingKey != nil {
		forms++
	}
	if source.Satoshis != nil {
		forms++
	}
	if source.Script != nil {
		forms++
	}
	if source.AdmitIndex != nil {
		forms++
	}
	if source.Literal != nil {
		forms++
	}
	if source.Capture != nil {
		forms++
	}
	if forms != 1 {
		return lengthRange{}, false, "", ctx.fail(CodeInvalid, "capture %q source must select exactly one form", name)
	}
	if source.Field != nil {
		if source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil {
			return lengthRange{}, false, "", ctx.at("field").fail(CodeInvalid, "capture %q field source has extra fields", name)
		}
		if *source.Field < -maxFields || *source.Field >= maxFields {
			return lengthRange{}, false, "", ctx.at("field").fail(CodeCapExceeded, "field index cap is %d", maxFields)
		}
		if !script.hasFields || !fieldGuaranteed(*source.Field, script.fieldsMin) {
			return lengthRange{}, false, "", ctx.at("field").fail(CodeInvalid, "capture %q references unavailable field %d", name, *source.Field)
		}
		return lengthRange{}, true, "bytes", nil
	}
	if source.Slot != nil {
		if source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil {
			return lengthRange{}, false, "", ctx.at("slot").fail(CodeInvalid, "capture %q slot source has extra fields", name)
		}
		length, exists := script.slots[*source.Slot]
		if !exists {
			return lengthRange{}, false, "", ctx.at("slot").fail(CodeInvalid, "capture %q references unknown slot %q", name, *source.Slot)
		}
		return length, true, "bytes", nil
	}
	if source.LockingKey != nil {
		if !*source.LockingKey || source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil || !script.locking {
			return lengthRange{}, false, "", ctx.at("locking_key").fail(CodeInvalid, "capture %q locking_key is unavailable", name)
		}
		return lengthRange{known: true, min: 33, max: 33}, true, "bytes", nil
	}
	if source.Satoshis != nil {
		if !*source.Satoshis || source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil {
			return lengthRange{}, false, "", ctx.at("satoshis").fail(CodeInvalid, "capture %q has invalid satoshis source", name)
		}
		return lengthRange{}, false, "number", nil
	}
	if source.Script != nil {
		if !*source.Script || source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil {
			return lengthRange{}, false, "", ctx.at("script").fail(CodeInvalid, "capture %q has invalid script source", name)
		}
		return lengthRange{}, true, "bytes", nil
	}
	if source.AdmitIndex != nil {
		if !*source.AdmitIndex || source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil || (admit.Output != "self" && admit.Output != "offset") {
			return lengthRange{}, false, "", ctx.at("admit_index").fail(CodeInvalid, "capture %q has invalid admit_index source", name)
		}
		return lengthRange{}, false, "number", nil
	}
	if source.Literal != nil {
		if source.Range != nil || source.JSONPath != nil || source.NestedTemplate != nil || source.Delimited != nil {
			return lengthRange{}, false, "", ctx.at("literal").fail(CodeInvalid, "capture %q literal source has extra fields", name)
		}
		if source.Literal.String != nil && source.Literal.Number == nil {
			length := uint64(len(*source.Literal.String))
			return lengthRange{known: true, min: length, max: length}, true, "bytes", nil
		}
		if source.Literal.Number != nil && source.Literal.String == nil {
			return lengthRange{}, false, "number", nil
		}
		return lengthRange{}, false, "", ctx.at("literal").fail(CodeInvalid, "capture %q literal must be one string or number", name)
	}

	previous, exists := earlier[*source.Capture]
	if !exists {
		return lengthRange{}, false, "", ctx.at("capture").fail(CodeInvalid, "capture %q references non-earlier capture %q", name, *source.Capture)
	}
	if count(source.Range != nil, source.JSONPath != nil, source.NestedTemplate != nil, source.Delimited != nil) != 1 {
		return lengthRange{}, false, "", ctx.at("capture").fail(CodeInvalid, "capture %q requires exactly one of range, json_path, nested_template, or delimited", name)
	}
	if source.Range != nil {
		if !bytesLike(previous.typ) {
			return lengthRange{}, false, "", ctx.at("range").fail(CodeInvalid, "capture %q range source %q is not bytes-like", name, *source.Capture)
		}
		rangeValue := *source.Range
		if len(rangeValue) != 2 || rangeValue[0] < 0 || rangeValue[1] < rangeValue[0] {
			return lengthRange{}, false, "", ctx.at("range").fail(CodeInvalid, "capture %q range must be [start,end] with 0 <= start <= end", name)
		}
		if previous.length.known && uint64(rangeValue[1]) > previous.length.min {
			return lengthRange{}, false, "", ctx.at("range").fail(CodeInvalid, "capture %q range is not available for every source value", name)
		}
		length := uint64(rangeValue[1] - rangeValue[0])
		return lengthRange{known: true, min: length, max: length}, true, "bytes", nil
	}
	if source.NestedTemplate != nil {
		if !bytesLike(previous.typ) {
			return lengthRange{}, false, "", ctx.at("nested_template").fail(CodeInvalid, "capture %q nested_template source %q is not bytes-like", name, *source.Capture)
		}
		if source.NestedTemplate.Trailing == "" {
			source.NestedTemplate.Trailing = "none"
		}
		if source.NestedTemplate.Trailing != "none" && source.NestedTemplate.Trailing != "any" {
			return lengthRange{}, false, "", ctx.at("nested_template", "trailing").fail(CodeInvalid, "nested_template trailing must be none or any")
		}
		nested, err := validateTemplate(ctx.at("nested_template"), *source.NestedTemplate, true)
		if err != nil {
			return lengthRange{}, false, "", err
		}
		length, exists := nested.slots[name]
		if !exists {
			return lengthRange{}, false, "", ctx.at("nested_template", "parts").fail(CodeInvalid, "nested_template must bind slot %q", name)
		}
		return length, true, "bytes", nil
	}
	if source.Delimited != nil {
		if !bytesLike(previous.typ) {
			return lengthRange{}, false, "", ctx.at("delimited").fail(CodeInvalid, "capture %q delimited source %q is not bytes-like", name, *source.Capture)
		}
		start, startErr := decodeLowerHex(source.Delimited.StartHex)
		end, endErr := decodeLowerHex(source.Delimited.EndHex)
		if startErr != nil || endErr != nil || len(start) == 0 || len(end) == 0 {
			return lengthRange{}, false, "", ctx.at("delimited", "start_hex").fail(CodeInvalid, "capture %q delimited markers must be non-empty lowercase hex", name)
		}
		if len(start) > maxDelimiterBytes || len(end) > maxDelimiterBytes {
			return lengthRange{}, false, "", ctx.at("delimited", "start_hex").fail(CodeCapExceeded, "delimited marker bytes cap is %d", maxDelimiterBytes)
		}
		if source.Delimited.MaxScan == 0 || source.Delimited.MaxScan > maxPartLength {
			return lengthRange{}, false, "", ctx.at("delimited", "max_scan").fail(CodeCapExceeded, "delimited max_scan cap is %d", maxPartLength)
		}
		if source.Delimited.Search != "bytes" && source.Delimited.Search != "hex_text" {
			return lengthRange{}, false, "", ctx.at("delimited", "search").fail(CodeInvalid, "capture %q delimited search must be bytes or hex_text", name)
		}
		return lengthRange{known: true, max: source.Delimited.MaxScan}, true, "bytes", nil
	}
	if previous.typ != "json" && previous.typ != "json_any" && previous.typ != "typed_record" {
		return lengthRange{}, false, "", ctx.at("json_path").fail(CodeInvalid, "capture %q json_path source %q is not json", name, *source.Capture)
	}
	if len(*source.JSONPath) > maxJSONPathDepth {
		return lengthRange{}, false, "", ctx.at("json_path").fail(CodeCapExceeded, "json_path depth cap is %d", maxJSONPathDepth)
	}
	if len(*source.JSONPath) == 0 {
		return lengthRange{}, false, "", ctx.at("json_path").fail(CodeInvalid, "capture %q json_path must not be empty", name)
	}
	for i, element := range *source.JSONPath {
		if element.Index != nil && *element.Index < 0 {
			return lengthRange{}, false, "", ctx.at("json_path", i).fail(CodeInvalid, "capture %q json_path indexes must be non-negative", name)
		}
	}
	return lengthRange{}, false, "json_value", nil
}

func applyCaptureLength(ctx validationContext, name string, capture Capture, source lengthRange, byteSource bool) (lengthRange, error) {
	if capture.Len != nil && (capture.LenMin != nil || capture.LenMax != nil) {
		return lengthRange{}, ctx.at("len").fail(CodeInvalid, "capture %q len cannot be combined with len_min or len_max", name)
	}
	if (capture.Len != nil || capture.LenMin != nil || capture.LenMax != nil) && !byteSource {
		return lengthRange{}, ctx.at("len").fail(CodeInvalid, "capture %q length modifiers require a byte source", name)
	}
	if capture.Len != nil {
		return intersectLength(ctx.at("len"), name, source, *capture.Len, *capture.Len)
	}
	if capture.LenMin == nil && capture.LenMax == nil {
		return source, nil
	}
	minimum := uint64(0)
	maximum := ^uint64(0)
	if capture.LenMin != nil {
		minimum = *capture.LenMin
	}
	if capture.LenMax != nil {
		maximum = *capture.LenMax
	}
	if minimum > maximum {
		return lengthRange{}, ctx.at("len_min").fail(CodeInvalid, "capture %q len_min exceeds len_max", name)
	}
	return intersectLength(ctx.at("len_min"), name, source, minimum, maximum)
}

func intersectLength(ctx validationContext, name string, source lengthRange, minimum, maximum uint64) (lengthRange, error) {
	if source.known {
		if minimum < source.min {
			minimum = source.min
		}
		if maximum > source.max {
			maximum = source.max
		}
	}
	if minimum > maximum {
		return lengthRange{}, ctx.fail(CodeInvalid, "capture %q length constraint cannot match its source", name)
	}
	return lengthRange{known: true, min: minimum, max: maximum}, nil
}

func validateCaptureType(ctx validationContext, name, typ, sourceKind string, length lengthRange) error {
	if sourceKind == "number" && !numericType(typ) {
		return ctx.fail(CodeInvalid, "capture %q satoshis source requires a numeric type", name)
	}
	if sourceKind == "json_value" && typ == "typed_record" {
		return ctx.fail(CodeInvalid, "capture %q typed_record cannot read a json_path value", name)
	}
	if typ == "uint_le" && length.known && (length.min < 1 || length.max > 8) {
		return ctx.fail(CodeInvalid, "capture %q uint_le source must be 1..8 bytes", name)
	}
	if typ == "pubkey" && length.known && (length.min > 33 || length.max < 33) {
		return ctx.fail(CodeInvalid, "capture %q pubkey source cannot be 33 bytes", name)
	}
	if typ == "p2pkh_address" && (!length.known || length.min != 20 || length.max != 20) {
		return ctx.fail(CodeInvalid, "capture %q p2pkh_address source must be exactly 20 bytes", name)
	}
	return nil
}

func resultLength(typ string, source lengthRange) lengthRange {
	if typ == "pubkey" {
		return lengthRange{known: true, min: 33, max: 33}
	}
	if typ == "p2pkh_address" {
		return lengthRange{known: true, min: 20, max: 20}
	}
	return source
}

func fieldGuaranteed(index, minimum int) bool {
	if minimum <= 0 {
		return false
	}
	if index >= 0 {
		return index < minimum
	}
	return -index <= minimum
}

func validNormalize(value string) bool {
	switch value {
	case "none", "ascii_lower", "unicode_upper", "unicode_lower":
		return true
	default:
		return false
	}
}

func bytesLike(typ string) bool {
	switch typ {
	case "bytes", "utf8", "hex", "pubkey":
		return true
	default:
		return false
	}
}

func numericType(typ string) bool {
	switch typ {
	case "uint_le", "varint", "uint_string", "int":
		return true
	default:
		return false
	}
}
