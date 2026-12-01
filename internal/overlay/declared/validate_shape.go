package declared

import "unicode/utf8"

func validateASCIIShape(ctx validationContext, check *Check, captures map[string]captureInfo) error {
	allowed := checkA | checkClass | checkLenMin | checkLenMax | checkSegments
	if err := allowedCheckFields(ctx, check, allowed); err != nil {
		return err
	}
	info, err := requireCapture(ctx.at("a"), check.A, "ascii_shape.a", captures)
	if err != nil {
		return err
	}
	if info.typ != "utf8" && info.typ != "bytes" {
		return ctx.at("a").fail(CodeInvalid, "ascii_shape requires a utf8 or bytes capture")
	}
	if (check.Class == nil) == (check.Segments == nil) {
		return ctx.fail(CodeInvalid, "ascii_shape requires exactly one class or segments")
	}
	if check.Class != nil {
		if check.LenMin == nil || check.LenMax == nil {
			return ctx.at("class").fail(CodeInvalid, "ascii_shape class requires len_min and len_max")
		}
		return validateShapeClass(ctx, *check.Class, *check.LenMin, *check.LenMax)
	}
	if check.LenMin != nil || check.LenMax != nil {
		return ctx.at("segments").fail(CodeInvalid, "ascii_shape segments cannot have top-level lengths")
	}
	segments := *check.Segments
	if len(segments) == 0 {
		return ctx.at("segments").fail(CodeInvalid, "ascii_shape segments must not be empty")
	}
	if len(segments) > maxShapeSegments {
		return ctx.at("segments").fail(CodeCapExceeded, "ascii_shape segments cap is %d", maxShapeSegments)
	}
	for i, segment := range segments {
		segmentCtx := ctx.at("segments", i)
		if (segment.Class == nil) == (segment.Literal == nil) {
			return segmentCtx.fail(CodeInvalid, "ascii_shape segment %d must select class or literal", i)
		}
		if segment.Literal != nil {
			if segment.LenMin != nil || segment.LenMax != nil || *segment.Literal == "" || !asciiString(*segment.Literal) {
				return segmentCtx.at("literal").fail(CodeInvalid, "ascii_shape segment %d literal must be non-empty ASCII without lengths", i)
			}
			continue
		}
		if segment.LenMin == nil || segment.LenMax == nil {
			return segmentCtx.at("class").fail(CodeInvalid, "ascii_shape segment %d class requires lengths", i)
		}
		if err := validateShapeClass(segmentCtx, *segment.Class, *segment.LenMin, *segment.LenMax); err != nil {
			return err
		}
		if i != len(segments)-1 && *segment.LenMin != *segment.LenMax {
			return segmentCtx.at("len_min").fail(CodeInvalid, "only the final ascii_shape class segment may have a variable length")
		}
	}
	return nil
}

func validateShapeClass(ctx validationContext, class string, minimum, maximum uint64) error {
	switch class {
	case "hex", "decimal", "upper_alnum", "alnum":
	default:
		return ctx.at("class").fail(CodeInvalid, "ascii_shape class %q is invalid", class)
	}
	if minimum > maximum {
		return ctx.at("len_min").fail(CodeInvalid, "ascii_shape len_min exceeds len_max")
	}
	if maximum > maxPartLength {
		return ctx.at("len_max").fail(CodeCapExceeded, "ascii_shape len_max cap is %d", maxPartLength)
	}
	return nil
}

func asciiString(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for i := range value {
		if value[i] > 0x7f {
			return false
		}
	}
	return true
}
