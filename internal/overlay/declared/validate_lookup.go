package declared

func validateLookup(ctx validationContext, lookup *Lookup, captures map[string]captureInfo) error {
	if lookup.Record == nil || lookup.Indexes == nil || lookup.Selectors == nil || lookup.Exclusive == nil {
		return ctx.fail(CodeInvalid, "lookup record, indexes, selectors, and exclusive are required")
	}
	if len(lookup.Record) > maxRecord {
		return ctx.at("record").fail(CodeCapExceeded, "lookup.record cap is value")
	}
	if err := validateCaptureNames(ctx.at("record"), "lookup.record", lookup.Record, captures); err != nil {
		return err
	}
	indexes, err := validateIndexes(ctx.at("indexes"), lookup.Indexes, captures)
	if err != nil {
		return err
	}
	if len(lookup.Selectors) > maxSelectors {
		return ctx.at("selectors").fail(CodeCapExceeded, "lookup.selectors cap is value")
	}
	queryFields := make(queryMembers)
	firstGroups := make(map[string]int)
	for i := range lookup.Selectors {
		selector := &lookup.Selectors[i]
		selectorCtx := ctx.at("selectors", i)
		if err := queryFields.add(selector.Field, selector.Type); err != nil {
			return selectorCtx.at("field").wrap(err)
		}
		if selector.FirstGroup != nil {
			if !captureNameRE.MatchString(*selector.FirstGroup) {
				return selectorCtx.at("first_group").fail(CodeInvalid, "selector value has invalid first_group")
			}
			firstGroups[*selector.FirstGroup]++
		}
		if err := validateSelector(selectorCtx, selector, indexes, captures); err != nil {
			return err
		}
		if selector.MultiModeField != nil {
			if err := queryFields.add(*selector.MultiModeField, "string"); err != nil {
				return selectorCtx.at("multi_mode_field").wrap(err)
			}
		}
	}
	if lookup.Combine != "first" && lookup.Combine != "and" {
		return ctx.at("combine").fail(CodeInvalid, "lookup.combine must be first or and")
	}
	for _, members := range firstGroups {
		if lookup.Combine != "and" || members < 2 {
			return ctx.at("combine").fail(CodeInvalid, "first_group value requires combine=and and at least two selectors")
		}
	}
	if lookup.RequireSelector == nil {
		return ctx.at("require_selector").fail(CodeInvalid, "lookup.require_selector is required")
	}
	if err := validateQueryPolicy(ctx, lookup, queryFields, indexes, captures); err != nil {
		return err
	}
	return validateLegacy(ctx.at("legacy"), &lookup.Legacy, captures)
}

func validateIndexes(ctx validationContext, values []Index, captures map[string]captureInfo) (map[string]Index, error) {
	if len(values) > maxIndexes {
		return nil, ctx.fail(CodeCapExceeded, "lookup.indexes cap is value")
	}
	indexes := make(map[string]Index, len(values))
	for i := range values {
		index := &values[i]
		indexCtx := ctx.at(i)
		if !captureNameRE.MatchString(index.Name) {
			return nil, indexCtx.at("name").fail(CodeInvalid, "lookup index has invalid name")
		}
		if _, duplicate := indexes[index.Name]; duplicate {
			return nil, indexCtx.at("name").fail(CodeInvalid, "lookup index name is duplicated")
		}
		capture, exists := captures[index.Capture]
		if !exists {
			return nil, indexCtx.at("capture").fail(CodeInvalid, "lookup index value references unknown capture value")
		}
		if index.Normalize == "" {
			index.Normalize = capture.normalize
		}
		if !validNormalize(index.Normalize) || (index.Normalize != "none" && !stringType(capture.typ)) {
			return nil, indexCtx.at("normalize").fail(CodeInvalid, "lookup index value has invalid normalization")
		}
		switch index.Mode {
		case "exact":
		case "lower":
			if index.Normalize != "ascii_lower" && index.Normalize != "unicode_lower" {
				return nil, indexCtx.at("normalize").fail(CodeInvalid, "lower index value must name ascii_lower or unicode_lower")
			}
		case "multi":
			if capture.typ != "json" && capture.typ != "json_any" {
				return nil, indexCtx.at("mode").fail(CodeInvalid, "multi index value requires a json or json_any capture")
			}
		default:
			return nil, indexCtx.at("mode").fail(CodeInvalid, "lookup index value has invalid mode value")
		}
		indexes[index.Name] = *index
	}
	return indexes, nil
}

func validateSelector(ctx validationContext, selector *Selector, indexes map[string]Index, captures map[string]captureInfo) error {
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
		return ctx.at("presence").fail(CodeInvalid, "presence must be present or nonempty")
	}
	if selector.Trim != "none" && selector.Trim != "unicode_space" {
		return ctx.at("trim").fail(CodeInvalid, "trim must be none or unicode_space")
	}
	if !validNormalize(selector.Normalize) {
		return ctx.at("normalize").fail(CodeInvalid, "normalize is invalid")
	}
	if selector.Match == "" {
		selector.Match = "exact"
	}
	if selector.Match != "exact" && selector.Match != "unicode_equal_fold" {
		return ctx.at("match").fail(CodeInvalid, "match must be exact or unicode_equal_fold")
	}
	if selector.Outpoint != nil {
		if !*selector.Outpoint || selector.Index != nil || selector.Multi != nil || selector.MultiModeField != nil || selector.Match != "exact" || selector.Normalize != "none" {
			return ctx.at("outpoint").fail(CodeInvalid, "outpoint selector has incompatible fields")
		}
		if len(selector.OutpointForms) == 0 {
			return ctx.at("outpoint_forms").fail(CodeInvalid, "outpoint selector requires outpoint_forms")
		}
		if selector.Type != "string" {
			return ctx.at("type").fail(CodeInvalid, "outpoint selector type must be string")
		}
		seen := make(map[string]struct{}, len(selector.OutpointForms))
		for i, form := range selector.OutpointForms {
			if form != "underscore" && form != "dot" {
				return ctx.at("outpoint_forms", i).fail(CodeInvalid, "outpoint form value must be underscore or dot")
			}
			if _, duplicate := seen[form]; duplicate {
				return ctx.at("outpoint_forms", i).fail(CodeInvalid, "outpoint form value is duplicated")
			}
			seen[form] = struct{}{}
		}
		return nil
	}
	if selector.OutpointForms != nil {
		return ctx.at("outpoint_forms").fail(CodeInvalid, "outpoint_forms requires an outpoint selector")
	}
	if selector.Index == nil {
		return ctx.at("index").fail(CodeInvalid, "index is required")
	}
	index, exists := indexes[*selector.Index]
	if !exists {
		return ctx.at("index").fail(CodeInvalid, "references unknown index value")
	}
	if selector.Normalize != index.Normalize {
		return ctx.at("normalize").fail(CodeInvalid, "selector normalize must equal its index normalize")
	}
	capture := captures[index.Capture]
	if selector.Match == "unicode_equal_fold" && (!stringType(capture.typ) || index.Mode == "multi") {
		return ctx.at("match").fail(CodeInvalid, "unicode_equal_fold requires a textual capture")
	}
	if selector.Trim != "none" && !stringType(capture.typ) {
		return ctx.at("trim").fail(CodeInvalid, "trim requires a textual capture")
	}
	if selector.Multi != nil {
		if *selector.Multi != "all" && *selector.Multi != "any" {
			return ctx.at("multi").fail(CodeInvalid, "multi selector requires multi all or any")
		}
		if selector.MultiModeField == nil || index.Mode != "multi" {
			return ctx.at("multi_mode_field").fail(CodeInvalid, "multi selector requires multi_mode_field and a multi index")
		}
		if selector.Type != "array" {
			return ctx.at("type").fail(CodeInvalid, "multi selector type must be array")
		}
		return nil
	}
	if want := selectorJSONType(capture.typ); selector.Type != want {
		switch want {
		case "string":
			return ctx.at("type").fail(CodeInvalid, "selector type must be string")
		case "integer":
			return ctx.at("type").fail(CodeInvalid, "selector type must be integer")
		case "json":
			return ctx.at("type").fail(CodeInvalid, "selector type must be json")
		default:
			return ctx.at("type").fail(CodeInvalid, "selector type is invalid")
		}
	}
	if selector.MultiModeField != nil || index.Mode == "multi" {
		return ctx.at("multi").fail(CodeInvalid, "scalar selector cannot use multi fields or a multi index")
	}
	return nil
}

func validateCaptureNames(ctx validationContext, field string, names []string, captures map[string]captureInfo) error {
	seen := make(map[string]struct{}, len(names))
	for i, name := range names {
		if _, exists := captures[name]; !exists {
			return ctx.at(i).fail(CodeInvalid, "value references unknown capture value")
		}
		if _, duplicate := seen[name]; duplicate {
			return ctx.at(i).fail(CodeInvalid, "value repeats capture value")
		}
		seen[name] = struct{}{}
	}
	return nil
}
