package declared

func validateScript(ctx validationContext, script Script) (scriptInfo, error) {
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
		return scriptInfo{}, ctx.fail(CodeInvalid, "script must select exactly one form")
	}
	if script.PushDrop != nil {
		formCtx := ctx.at("pushdrop")
		if !script.PushDrop.fieldsMinSet || !script.PushDrop.fieldsMaxSet {
			return scriptInfo{}, formCtx.at("fields_min").fail(CodeInvalid, "pushdrop fields_min and fields_max are required")
		}
		if err := validateFieldBounds(formCtx, script.PushDrop.FieldsMin, script.PushDrop.FieldsMax); err != nil {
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
		formCtx := ctx.at("op_return")
		if script.OpReturn.Safe == nil {
			return scriptInfo{}, formCtx.at("safe").fail(CodeInvalid, "op_return.safe is required")
		}
		if !script.OpReturn.fieldsMinSet || !script.OpReturn.fieldsMaxSet {
			return scriptInfo{}, formCtx.at("fields_min").fail(CodeInvalid, "op_return fields_min and fields_max are required")
		}
		if err := validateFieldBounds(formCtx, script.OpReturn.FieldsMin, script.OpReturn.FieldsMax); err != nil {
			return scriptInfo{}, err
		}
		if script.OpReturn.Trailing == "" {
			script.OpReturn.Trailing = "refuse"
		}
		if script.OpReturn.Trailing != "refuse" && script.OpReturn.Trailing != "stop_at_nonpush" {
			return scriptInfo{}, formCtx.at("trailing").fail(CodeInvalid, "op_return.trailing must be refuse or stop_at_nonpush")
		}
		if script.OpReturn.ExtraFields == "" {
			script.OpReturn.ExtraFields = "refuse"
		}
		if script.OpReturn.ExtraFields != "refuse" && script.OpReturn.ExtraFields != "ignore" {
			return scriptInfo{}, formCtx.at("extra_fields").fail(CodeInvalid, "op_return.extra_fields must be refuse or ignore")
		}
		return scriptInfo{
			fieldsMin: script.OpReturn.FieldsMin,
			fieldsMax: script.OpReturn.FieldsMax,
			hasFields: true,
		}, nil
	}
	return validateTemplate(ctx.at("template"), *script.Template, false)
}

func validateFieldBounds(ctx validationContext, minimum, maximum int) error {
	if minimum < 0 || maximum < minimum {
		return ctx.at("fields_min").fail(CodeInvalid, "fields_min and fields_max must satisfy 0 <= min <= max")
	}
	if maximum > maxFields {
		return ctx.at("fields_max").fail(CodeCapExceeded, "field count cap is %d", maxFields)
	}
	return nil
}

func validateTemplate(ctx validationContext, template TemplateScript, nested bool) (scriptInfo, error) {
	if len(template.Parts) > maxTemplateParts {
		return scriptInfo{}, ctx.at("parts").fail(CodeCapExceeded, "parts per template cap is %d", maxTemplateParts)
	}
	if len(template.Parts) == 0 {
		return scriptInfo{}, ctx.at("parts").fail(CodeInvalid, "template.parts must not be empty")
	}
	if template.Trailing != "" && template.Trailing != "none" && template.Trailing != "any" {
		return scriptInfo{}, ctx.at("trailing").fail(CodeInvalid, "template.trailing must be none or any")
	}
	info := scriptInfo{slots: make(map[string]lengthRange)}
	literalBytes := 0
	var variableBytes uint64
	for i := range template.Parts {
		part := &template.Parts[i]
		partCtx := ctx.at("parts", i)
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
			return scriptInfo{}, partCtx.fail(CodeInvalid, "template part %d must select exactly one form", i)
		}
		if part.Hex != nil {
			if part.Len != nil || part.LenMin != nil || part.LenMax != nil || part.Encoding != "" {
				return scriptInfo{}, partCtx.at("hex").fail(CodeInvalid, "template hex part %d cannot have length or encoding fields", i)
			}
			decoded, err := decodeLowerHex(*part.Hex)
			if err != nil || len(decoded) == 0 {
				return scriptInfo{}, partCtx.at("hex").fail(CodeInvalid, "template hex part %d must be non-empty lowercase hex", i)
			}
			literalBytes += len(decoded)
			if literalBytes > maxTemplateLiteral {
				return scriptInfo{}, partCtx.at("hex").fail(CodeCapExceeded, "literal bytes per template cap is %d", maxTemplateLiteral)
			}
			continue
		}
		if part.Push != nil {
			if part.Encoding == "" {
				part.Encoding = "minimal"
			}
			if part.Encoding != "minimal" && part.Encoding != "any" {
				return scriptInfo{}, partCtx.at("encoding").fail(CodeInvalid, "template push part %d encoding must be minimal or any", i)
			}
		} else if part.Encoding != "" {
			return scriptInfo{}, partCtx.at("encoding").fail(CodeInvalid, "template part %d encoding is only valid for push", i)
		}
		if part.VarintPush != nil && !nested {
			return scriptInfo{}, partCtx.at("varint_push").fail(CodeInvalid, "varint_push is only valid in a nested_template")
		}

		slot := part.Push
		if slot == nil {
			slot = part.Raw
		}
		if slot == nil {
			slot = part.VarintPush
		}
		if !captureNameRE.MatchString(*slot) {
			return scriptInfo{}, partCtx.fail(CodeInvalid, "template slot %q is invalid", *slot)
		}
		if _, duplicate := info.slots[*slot]; duplicate {
			return scriptInfo{}, partCtx.fail(CodeInvalid, "template slot %q is duplicated", *slot)
		}
		length, err := validatePartLength(partCtx, *part, part.Raw != nil, part.VarintPush != nil)
		if err != nil {
			return scriptInfo{}, err
		}
		if length.max > maxTemplateVariable-variableBytes {
			return scriptInfo{}, partCtx.fail(CodeCapExceeded, "variable bytes per template cap is %d", maxTemplateVariable)
		}
		variableBytes += length.max
		info.slots[*slot] = length
	}
	return info, nil
}

func validatePartLength(ctx validationContext, part TemplatePart, raw, maxOnly bool) (lengthRange, error) {
	if part.Len != nil {
		if part.LenMin != nil || part.LenMax != nil {
			return lengthRange{}, ctx.at("len").fail(CodeInvalid, "len cannot be combined with len_min or len_max")
		}
		if *part.Len > maxPartLength {
			return lengthRange{}, ctx.at("len").fail(CodeCapExceeded, "push/raw len_max cap is %d", maxPartLength)
		}
		if raw && *part.Len == 0 {
			return lengthRange{}, ctx.at("len").fail(CodeInvalid, "raw len must be positive")
		}
		return lengthRange{known: true, min: *part.Len, max: *part.Len}, nil
	}
	if raw {
		return lengthRange{}, ctx.at("len").fail(CodeInvalid, "raw part requires len")
	}
	if part.LenMax == nil || (!maxOnly && part.LenMin == nil) {
		return lengthRange{}, ctx.at("len_max").fail(CodeInvalid, "push part requires len or both len_min and len_max")
	}
	minimum := uint64(0)
	if part.LenMin != nil {
		minimum = *part.LenMin
	}
	if minimum > *part.LenMax {
		return lengthRange{}, ctx.at("len_min").fail(CodeInvalid, "len_min exceeds len_max")
	}
	if *part.LenMax > maxPartLength {
		return lengthRange{}, ctx.at("len_max").fail(CodeCapExceeded, "push/raw len_max cap is %d", maxPartLength)
	}
	return lengthRange{known: true, min: minimum, max: *part.LenMax}, nil
}

func validateCombinedTemplateCaps(ctx validationContext, rule *Rule) error {
	templates := make([]*TemplateScript, 0, len(rule.Captures)+1)
	contexts := make([]validationContext, 0, len(rule.Captures)+1)
	if rule.Script.Template != nil {
		templates = append(templates, rule.Script.Template)
		contexts = append(contexts, ctx.at("script", "template"))
	}
	for i := range rule.Captures {
		if nested := rule.Captures[i].Capture.From.NestedTemplate; nested != nil {
			templates = append(templates, nested)
			contexts = append(contexts, ctx.at("captures", i, "from", "nested_template"))
		}
	}
	parts, literals := 0, 0
	var variable uint64
	for templateIndex, template := range templates {
		templateCtx := contexts[templateIndex]
		parts += len(template.Parts)
		if parts > maxTemplateParts {
			return templateCtx.at("parts").fail(CodeCapExceeded, "parts across outer and nested templates cap is %d", maxTemplateParts)
		}
		for i, part := range template.Parts {
			if part.Hex != nil {
				literals += len(*part.Hex) / 2
				if literals > maxTemplateLiteral {
					return templateCtx.at("parts", i, "hex").fail(CodeCapExceeded, "literal bytes across outer and nested templates cap is %d", maxTemplateLiteral)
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
				return templateCtx.at("parts", i).fail(CodeCapExceeded, "variable bytes across outer and nested templates cap is %d", maxTemplateVariable)
			}
			variable += maximum
		}
	}
	return nil
}

func validateAdmit(ctx validationContext, admit Admit) error {
	switch admit.Output {
	case "self":
		if admit.Offset != nil || admit.TargetNotOpReturn != nil || admit.TargetSpendable != nil {
			return ctx.at("offset").fail(CodeInvalid, "self admit cannot have offset fields")
		}
		return nil
	case "offset":
		if admit.Offset == nil || *admit.Offset == 0 || *admit.Offset < -8 || *admit.Offset > 8 {
			return ctx.at("offset").fail(CodeInvalid, "admit.offset must be non-zero and between -8 and 8")
		}
		if (admit.TargetNotOpReturn == nil) == (admit.TargetSpendable == nil) {
			return ctx.at("target_not_op_return").fail(CodeInvalid, "offset admit requires exactly one of target_not_op_return or target_spendable")
		}
		return nil
	default:
		return ctx.at("output").fail(CodeInvalid, "admit.output %q is invalid", admit.Output)
	}
}
