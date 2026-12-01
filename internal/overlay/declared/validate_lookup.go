package declared

func validateLookup(lookup *Lookup, captures map[string]captureInfo) error {
	if lookup.Record == nil || lookup.Indexes == nil || lookup.Selectors == nil || lookup.Exclusive == nil {
		return fail(CodeInvalid, "lookup record, indexes, selectors, and exclusive are required")
	}
	if len(lookup.Record) > maxRecord {
		return fail(CodeCapExceeded, "lookup.record cap is %d", maxRecord)
	}
	if err := validateCaptureNames("lookup.record", lookup.Record, captures); err != nil {
		return err
	}
	indexes, err := validateIndexes(lookup.Indexes, captures)
	if err != nil {
		return err
	}
	if len(lookup.Selectors) > maxSelectors {
		return fail(CodeCapExceeded, "lookup.selectors cap is %d", maxSelectors)
	}
	queryFields := make(queryMembers)
	firstGroups := make(map[string]int)
	for i := range lookup.Selectors {
		selector := &lookup.Selectors[i]
		if err := queryFields.add(selector.Field, selector.Type); err != nil {
			return fail(errorCode(err), "selector %d: %v", i, messageOf(err))
		}
		if selector.FirstGroup != nil {
			if !captureNameRE.MatchString(*selector.FirstGroup) {
				return fail(CodeInvalid, "selector %q has invalid first_group", selector.Field)
			}
			firstGroups[*selector.FirstGroup]++
		}
		if err := validateSelector(selector, indexes, captures); err != nil {
			return fail(errorCode(err), "selector %q: %v", selector.Field, messageOf(err))
		}
		if selector.MultiModeField != nil {
			if err := queryFields.add(*selector.MultiModeField, "string"); err != nil {
				return err
			}
		}
	}
	if lookup.Combine != "first" && lookup.Combine != "and" {
		return fail(CodeInvalid, "lookup.combine must be first or and")
	}
	for name, members := range firstGroups {
		if lookup.Combine != "and" || members < 2 {
			return fail(CodeInvalid, "first_group %q requires combine=and and at least two selectors", name)
		}
	}
	if lookup.RequireSelector == nil {
		return fail(CodeInvalid, "lookup.require_selector is required")
	}
	if err := validateQueryPolicy(lookup, queryFields, indexes, captures); err != nil {
		return err
	}
	return validateLegacy(&lookup.Legacy, captures)
}

func validateIndexes(values []Index, captures map[string]captureInfo) (map[string]Index, error) {
	if len(values) > maxIndexes {
		return nil, fail(CodeCapExceeded, "lookup.indexes cap is %d", maxIndexes)
	}
	indexes := make(map[string]Index, len(values))
	for i := range values {
		index := &values[i]
		if !captureNameRE.MatchString(index.Name) {
			return nil, fail(CodeInvalid, "lookup index %d has invalid name %q", i, index.Name)
		}
		if _, duplicate := indexes[index.Name]; duplicate {
			return nil, fail(CodeInvalid, "lookup index name %q is duplicated", index.Name)
		}
		capture, exists := captures[index.Capture]
		if !exists {
			return nil, fail(CodeInvalid, "lookup index %q references unknown capture %q", index.Name, index.Capture)
		}
		if index.Normalize == "" {
			index.Normalize = capture.normalize
		}
		if !validNormalize(index.Normalize) || (index.Normalize != "none" && !stringType(capture.typ)) {
			return nil, fail(CodeInvalid, "lookup index %q has invalid normalization", index.Name)
		}
		switch index.Mode {
		case "exact":
		case "lower":
			if index.Normalize != "ascii_lower" && index.Normalize != "unicode_lower" {
				return nil, fail(CodeInvalid, "lower index %q must name ascii_lower or unicode_lower", index.Name)
			}
		case "multi":
			if capture.typ != "json" && capture.typ != "json_any" {
				return nil, fail(CodeInvalid, "multi index %q requires a json or json_any capture", index.Name)
			}
		default:
			return nil, fail(CodeInvalid, "lookup index %q has invalid mode %q", index.Name, index.Mode)
		}
		indexes[index.Name] = *index
	}
	return indexes, nil
}

func validateSelector(selector *Selector, indexes map[string]Index, captures map[string]captureInfo) error {
	if selector.Presence == "" {
		selector.Presence = "present"
	}
	if selector.Trim == "" {
		selector.Trim = "none"
	}
	if selector.Normalize == "" {
		selector.Normalize = "none"
	}
	if selector.Presence != "present" && selector.Presence != "nonempty" {
		return fail(CodeInvalid, "presence must be present or nonempty")
	}
	if selector.Trim != "none" && selector.Trim != "unicode_space" {
		return fail(CodeInvalid, "trim must be none or unicode_space")
	}
	if !validNormalize(selector.Normalize) {
		return fail(CodeInvalid, "normalize is invalid")
	}
	if selector.Match == "" {
		selector.Match = "exact"
	}
	if selector.Match != "exact" && selector.Match != "unicode_equal_fold" {
		return fail(CodeInvalid, "match must be exact or unicode_equal_fold")
	}
	if selector.Outpoint != nil {
		if !*selector.Outpoint || selector.Index != nil || selector.Multi != nil || selector.MultiModeField != nil || selector.Match != "exact" || selector.Normalize != "none" {
			return fail(CodeInvalid, "outpoint selector has incompatible fields")
		}
		if len(selector.OutpointForms) == 0 {
			return fail(CodeInvalid, "outpoint selector requires outpoint_forms")
		}
		if selector.Type != "string" {
			return fail(CodeInvalid, "outpoint selector type must be string")
		}
		seen := make(map[string]struct{}, len(selector.OutpointForms))
		for _, form := range selector.OutpointForms {
			if form != "underscore" && form != "dot" {
				return fail(CodeInvalid, "outpoint form %q must be underscore or dot", form)
			}
			if _, duplicate := seen[form]; duplicate {
				return fail(CodeInvalid, "outpoint form %q is duplicated", form)
			}
			seen[form] = struct{}{}
		}
		return nil
	}
	if selector.OutpointForms != nil {
		return fail(CodeInvalid, "outpoint_forms requires an outpoint selector")
	}
	if selector.Index == nil {
		return fail(CodeInvalid, "index is required")
	}
	index, exists := indexes[*selector.Index]
	if !exists {
		return fail(CodeInvalid, "references unknown index %q", *selector.Index)
	}
	if selector.Normalize != index.Normalize {
		return fail(CodeInvalid, "selector normalize must equal its index normalize")
	}
	capture := captures[index.Capture]
	if selector.Match == "unicode_equal_fold" && (!stringType(capture.typ) || index.Mode == "multi") {
		return fail(CodeInvalid, "unicode_equal_fold requires a textual capture")
	}
	if selector.Trim != "none" && !stringType(capture.typ) {
		return fail(CodeInvalid, "trim requires a textual capture")
	}
	if selector.Multi != nil {
		if *selector.Multi != "all" && *selector.Multi != "any" {
			return fail(CodeInvalid, "multi selector requires multi all or any")
		}
		if selector.MultiModeField == nil || index.Mode != "multi" {
			return fail(CodeInvalid, "multi selector requires multi_mode_field and a multi index")
		}
		if selector.Type != "array" {
			return fail(CodeInvalid, "multi selector type must be array")
		}
		return nil
	}
	if want := selectorJSONType(capture.typ); selector.Type != want {
		return fail(CodeInvalid, "selector type must be %s for a %s capture", want, capture.typ)
	}
	if selector.MultiModeField != nil || index.Mode == "multi" {
		return fail(CodeInvalid, "scalar selector cannot use multi fields or a multi index")
	}
	return nil
}

func validateCaptureNames(field string, names []string, captures map[string]captureInfo) error {
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, exists := captures[name]; !exists {
			return fail(CodeInvalid, "%s references unknown capture %q", field, name)
		}
		if _, duplicate := seen[name]; duplicate {
			return fail(CodeInvalid, "%s repeats capture %q", field, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}
