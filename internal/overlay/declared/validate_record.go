package declared

func validateTypedRecordFields(ctx validationContext, name string, capture Capture) error {
	if capture.Type != "typed_record" {
		if len(capture.Fields) != 0 {
			return ctx.at("fields").fail(CodeInvalid, "capture %q fields require typed_record", name)
		}
		return nil
	}
	if capture.Default != nil {
		return ctx.at("default").fail(CodeInvalid, "capture %q typed_record cannot have a default", name)
	}
	if len(capture.Fields) == 0 {
		return ctx.at("fields").fail(CodeInvalid, "capture %q typed_record fields must not be empty", name)
	}
	if len(capture.Fields) > maxTypedRecordFields {
		return ctx.at("fields").fail(CodeCapExceeded, "typed_record fields cap is %d", maxTypedRecordFields)
	}
	seen := make(map[string]string, len(capture.Fields))
	for i, field := range capture.Fields {
		fieldCtx := ctx.at("fields", i)
		if field.Name == "" || len(field.Name) > maxJSONKeyBytes {
			return fieldCtx.at("name").fail(CodeInvalid, "capture %q typed_record field %d has invalid name", name, i)
		}
		switch field.Type {
		case "string", "int64", "number", "raw":
		default:
			return fieldCtx.at("type").fail(CodeInvalid, "capture %q typed_record field %q has invalid type %q", name, field.Name, field.Type)
		}
		folded := jsonFold(field.Name)
		if previous, duplicate := seen[folded]; duplicate {
			return fieldCtx.at("name").fail(CodeInvalid, "capture %q typed_record field %q duplicates %q under case folding", name, field.Name, previous)
		}
		seen[folded] = field.Name
	}
	return nil
}

// validateLeadingZeros requires the leading-zero knob exactly on uint_string
// and uint_text captures.
func validateLeadingZeros(ctx validationContext, name string, capture Capture) error {
	if capture.Type != "uint_string" && capture.Type != "uint_text" {
		if capture.LeadingZeros != "" {
			return ctx.at("leading_zeros").fail(CodeInvalid, "capture %q leading_zeros requires uint_string or uint_text", name)
		}
		return nil
	}
	if capture.LeadingZeros != "allow" && capture.LeadingZeros != "refuse" {
		return ctx.at("leading_zeros").fail(CodeInvalid, "capture %q leading_zeros must be allow or refuse", name)
	}
	return nil
}
