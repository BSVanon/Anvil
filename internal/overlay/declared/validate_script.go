package declared

func validateScript(script Script) (scriptInfo, error) {
	forms := 0
	if script.PushDrop != nil {
		forms++
	}
	if script.OpReturn != nil {
		forms++
	}
	if script.Template != nil {
		forms++
	}
	if forms != 1 {
		return scriptInfo{}, fail(CodeInvalid, "script must select exactly one form")
	}
	if script.PushDrop != nil {
		if !script.PushDrop.fieldsMinSet || !script.PushDrop.fieldsMaxSet {
			return scriptInfo{}, fail(CodeInvalid, "pushdrop fields_min and fields_max are required")
		}
		if err := validateFieldBounds(script.PushDrop.FieldsMin, script.PushDrop.FieldsMax); err != nil {
			return scriptInfo{}, err
		}
		return scriptInfo{
			fieldsMin: script.PushDrop.FieldsMin,
			fieldsMax: script.PushDrop.FieldsMax,
			hasFields: true,
			locking:   true,
		}, nil
	}
	if script.OpReturn != nil {
		if script.OpReturn.Safe == nil {
			return scriptInfo{}, fail(CodeInvalid, "op_return.safe is required")
		}
		if !script.OpReturn.fieldsMinSet || !script.OpReturn.fieldsMaxSet {
			return scriptInfo{}, fail(CodeInvalid, "op_return fields_min and fields_max are required")
		}
		if err := validateFieldBounds(script.OpReturn.FieldsMin, script.OpReturn.FieldsMax); err != nil {
			return scriptInfo{}, err
		}
		if script.OpReturn.Trailing == "" {
			script.OpReturn.Trailing = "refuse"
		}
		if script.OpReturn.Trailing != "refuse" && script.OpReturn.Trailing != "stop_at_nonpush" {
			return scriptInfo{}, fail(CodeInvalid, "op_return.trailing must be refuse or stop_at_nonpush")
		}
		if script.OpReturn.ExtraFields == "" {
			script.OpReturn.ExtraFields = "refuse"
		}
		if script.OpReturn.ExtraFields != "refuse" && script.OpReturn.ExtraFields != "ignore" {
			return scriptInfo{}, fail(CodeInvalid, "op_return.extra_fields must be refuse or ignore")
		}
		return scriptInfo{
			fieldsMin: script.OpReturn.FieldsMin,
			fieldsMax: script.OpReturn.FieldsMax,
			hasFields: true,
		}, nil
	}
	return validateTemplate(*script.Template, false)
}

func validateFieldBounds(minimum, maximum int) error {
	if minimum < 0 || maximum < minimum {
		return fail(CodeInvalid, "fields_min and fields_max must satisfy 0 <= min <= max")
	}
	if maximum > maxFields {
		return fail(CodeCapExceeded, "field count cap is %d", maxFields)
	}
	return nil
}

func validateTemplate(template TemplateScript, nested bool) (scriptInfo, error) {
	if len(template.Parts) > maxTemplateParts {
		return scriptInfo{}, fail(CodeCapExceeded, "parts per template cap is %d", maxTemplateParts)
	}
	if len(template.Parts) == 0 {
		return scriptInfo{}, fail(CodeInvalid, "template.parts must not be empty")
	}
	if template.Trailing != "" && template.Trailing != "none" && template.Trailing != "any" {
		return scriptInfo{}, fail(CodeInvalid, "template.trailing must be none or any")
	}
	info := scriptInfo{slots: make(map[string]lengthRange)}
	literalBytes := 0
	var variableBytes uint64
	for i := range template.Parts {
		part := &template.Parts[i]
		kinds := 0
		if part.Hex != nil {
			kinds++
		}
		if part.Push != nil {
			kinds++
		}
		if part.Raw != nil {
			kinds++
		}
		if part.VarintPush != nil {
			kinds++
		}
		if kinds != 1 {
			return scriptInfo{}, fail(CodeInvalid, "template part %d must select exactly one form", i)
		}
		if part.Hex != nil {
			if part.Len != nil || part.LenMin != nil || part.LenMax != nil || part.Encoding != "" {
				return scriptInfo{}, fail(CodeInvalid, "template hex part %d cannot have length or encoding fields", i)
			}
			decoded, err := decodeLowerHex(*part.Hex)
			if err != nil || len(decoded) == 0 {
				return scriptInfo{}, fail(CodeInvalid, "template hex part %d must be non-empty lowercase hex", i)
			}
			literalBytes += len(decoded)
			if literalBytes > maxTemplateLiteral {
				return scriptInfo{}, fail(CodeCapExceeded, "literal bytes per template cap is %d", maxTemplateLiteral)
			}
			continue
		}
		if part.Push != nil {
			if part.Encoding == "" {
				part.Encoding = "minimal"
			}
			if part.Encoding != "minimal" && part.Encoding != "any" {
				return scriptInfo{}, fail(CodeInvalid, "template push part %d encoding must be minimal or any", i)
			}
		} else if part.Encoding != "" {
			return scriptInfo{}, fail(CodeInvalid, "template part %d encoding is only valid for push", i)
		}
		if part.VarintPush != nil && !nested {
			return scriptInfo{}, fail(CodeInvalid, "varint_push is only valid in a nested_template")
		}

		slot := part.Push
		if slot == nil {
			slot = part.Raw
		}
		if slot == nil {
			slot = part.VarintPush
		}
		if !captureNameRE.MatchString(*slot) {
			return scriptInfo{}, fail(CodeInvalid, "template slot %q is invalid", *slot)
		}
		if _, duplicate := info.slots[*slot]; duplicate {
			return scriptInfo{}, fail(CodeInvalid, "template slot %q is duplicated", *slot)
		}
		length, err := validatePartLength(*part, part.Raw != nil, part.VarintPush != nil)
		if err != nil {
			return scriptInfo{}, fail(errorCode(err), "template part %d: %v", i, messageOf(err))
		}
		if length.max > maxTemplateVariable-variableBytes {
			return scriptInfo{}, fail(CodeCapExceeded, "variable bytes per template cap is %d", maxTemplateVariable)
		}
		variableBytes += length.max
		info.slots[*slot] = length
	}
	return info, nil
}

func validatePartLength(part TemplatePart, raw, maxOnly bool) (lengthRange, error) {
	if part.Len != nil {
		if part.LenMin != nil || part.LenMax != nil {
			return lengthRange{}, fail(CodeInvalid, "len cannot be combined with len_min or len_max")
		}
		if *part.Len > maxPartLength {
			return lengthRange{}, fail(CodeCapExceeded, "push/raw len_max cap is %d", maxPartLength)
		}
		if raw && *part.Len == 0 {
			return lengthRange{}, fail(CodeInvalid, "raw len must be positive")
		}
		return lengthRange{known: true, min: *part.Len, max: *part.Len}, nil
	}
	if raw {
		return lengthRange{}, fail(CodeInvalid, "raw part requires len")
	}
	if part.LenMax == nil || (!maxOnly && part.LenMin == nil) {
		return lengthRange{}, fail(CodeInvalid, "push part requires len or both len_min and len_max")
	}
	minimum := uint64(0)
	if part.LenMin != nil {
		minimum = *part.LenMin
	}
	if minimum > *part.LenMax {
		return lengthRange{}, fail(CodeInvalid, "len_min exceeds len_max")
	}
	if *part.LenMax > maxPartLength {
		return lengthRange{}, fail(CodeCapExceeded, "push/raw len_max cap is %d", maxPartLength)
	}
	return lengthRange{known: true, min: minimum, max: *part.LenMax}, nil
}

func validateCombinedTemplateCaps(rule *Rule) error {
	templates := make([]*TemplateScript, 0, len(rule.Captures)+1)
	if rule.Script.Template != nil {
		templates = append(templates, rule.Script.Template)
	}
	for i := range rule.Captures {
		if nested := rule.Captures[i].Capture.From.NestedTemplate; nested != nil {
			templates = append(templates, nested)
		}
	}
	parts, literals := 0, 0
	var variable uint64
	for _, template := range templates {
		parts += len(template.Parts)
		if parts > maxTemplateParts {
			return fail(CodeCapExceeded, "parts across outer and nested templates cap is %d", maxTemplateParts)
		}
		for _, part := range template.Parts {
			if part.Hex != nil {
				literals += len(*part.Hex) / 2
				if literals > maxTemplateLiteral {
					return fail(CodeCapExceeded, "literal bytes across outer and nested templates cap is %d", maxTemplateLiteral)
				}
				continue
			}
			maximum := uint64(0)
			if part.Len != nil {
				maximum = *part.Len
			} else if part.LenMax != nil {
				maximum = *part.LenMax
			}
			if maximum > maxTemplateVariable-variable {
				return fail(CodeCapExceeded, "variable bytes across outer and nested templates cap is %d", maxTemplateVariable)
			}
			variable += maximum
		}
	}
	return nil
}

func validateAdmit(admit Admit) error {
	switch admit.Output {
	case "self":
		if admit.Offset != nil || admit.TargetNotOpReturn != nil || admit.TargetSpendable != nil {
			return fail(CodeInvalid, "self admit cannot have offset fields")
		}
		return nil
	case "offset":
		if admit.Offset == nil || *admit.Offset == 0 || *admit.Offset < -8 || *admit.Offset > 8 {
			return fail(CodeInvalid, "admit.offset must be non-zero and between -8 and 8")
		}
		if (admit.TargetNotOpReturn == nil) == (admit.TargetSpendable == nil) {
			return fail(CodeInvalid, "offset admit requires exactly one of target_not_op_return or target_spendable")
		}
		return nil
	default:
		return fail(CodeInvalid, "admit.output %q is invalid", admit.Output)
	}
}
