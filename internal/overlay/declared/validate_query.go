package declared

// validateQueryPolicy checks the query members other than selectors: unknown
// and ignored members, list_all, order, paging, expiry, and exclusive groups.
func validateQueryPolicy(ctx validationContext, lookup *Lookup, queryFields queryMembers, indexes map[string]Index, captures map[string]captureInfo) error {
	if lookup.UnknownFields == "" {
		lookup.UnknownFields = "refuse"
	}
	if lookup.UnknownFields != "refuse" && lookup.UnknownFields != "ignore" {
		return ctx.at("unknown_fields").fail(CodeInvalid, "lookup.unknown_fields must be refuse or ignore")
	}
	if len(lookup.IgnoredFields) > maxIgnoredFields {
		return ctx.at("ignored_fields").fail(CodeCapExceeded, "lookup.ignored_fields cap is value")
	}
	for i, field := range lookup.IgnoredFields {
		if field.Field == "" || len(field.Field) > maxJSONKeyBytes {
			return ctx.at("ignored_fields", i, "field").fail(CodeInvalid, "query field names must be 1..value bytes")
		}
		switch field.Type {
		case "string", "integer", "json", "array":
		default:
			return ctx.at("ignored_fields", i, "type").fail(CodeInvalid, "query field value has invalid type value")
		}
		if err := queryFields.add(field.Field, field.Type); err != nil {
			return ctx.at("ignored_fields", i, "field").wrap(err)
		}
	}
	if lookup.ListAll != nil {
		if lookup.ListAll.Value == "" {
			return ctx.at("list_all", "value").fail(CodeInvalid, "lookup.list_all value is required")
		}
		if lookup.ListAll.Mode == "" {
			lookup.ListAll.Mode = "bypass"
		}
		if lookup.ListAll.Mode != "bypass" && lookup.ListAll.Mode != "ignore" {
			return ctx.at("list_all", "mode").fail(CodeInvalid, "lookup.list_all mode must be bypass or ignore")
		}
		if err := queryFields.add(lookup.ListAll.Field, "string"); err != nil {
			return ctx.at("list_all", "field").wrap(err)
		}
	}
	if err := validateOrder(ctx, lookup, queryFields, indexes); err != nil {
		return err
	}
	if lookup.Paging != nil {
		if err := validatePaging(ctx.at("paging"), lookup.Paging, queryFields); err != nil {
			return err
		}
	}
	if lookup.HideExpired != nil {
		capture, exists := captures[lookup.HideExpired.Capture]
		if !exists || !numericType(capture.typ) {
			return ctx.at("hide_expired", "capture").fail(CodeInvalid, "hide_expired requires a numeric capture")
		}
		if lookup.HideExpired.Unit != "unix_seconds" {
			return ctx.at("hide_expired", "unit").fail(CodeInvalid, "hide_expired.unit must be unix_seconds")
		}
	}
	return validateExclusive(ctx.at("exclusive"), lookup.Exclusive, queryFields)
}

func validatePaging(ctx validationContext, paging *Paging, queryFields queryMembers) error {
	if paging.LimitField == paging.OffsetField {
		return ctx.at("offset_field").fail(CodeInvalid, "paging requires distinct limit_field and offset_field")
	}
	if paging.Max == 0 || paging.Max > maxPaging {
		return ctx.at("max").fail(CodeCapExceeded, "paging.max cap is value")
	}
	if paging.Default > paging.Max {
		return ctx.at("default").fail(CodeInvalid, "paging.default exceeds paging.max")
	}
	if paging.Coerce == "" {
		paging.Coerce = "refuse"
	}
	if paging.Coerce != "refuse" && paging.Coerce != "clamp" {
		return ctx.at("coerce").fail(CodeInvalid, "paging.coerce must be refuse or clamp")
	}
	for i, field := range []string{paging.LimitField, paging.OffsetField} {
		if err := queryFields.add(field, "integer"); err != nil {
			member := "limit_field"
			if i == 1 {
				member = "offset_field"
			}
			return ctx.at(member).wrap(err)
		}
	}
	return nil
}

func validateExclusive(ctx validationContext, groups [][]string, queryFields queryMembers) error {
	if len(groups) > maxExclusiveGroups {
		return ctx.fail(CodeCapExceeded, "lookup.exclusive groups cap is value")
	}
	for i, group := range groups {
		if len(group) < 2 {
			return ctx.at(i).fail(CodeInvalid, "lookup.exclusive group value requires at least two fields")
		}
		if len(group) > maxExclusiveMembers {
			return ctx.at(i).fail(CodeCapExceeded, "lookup.exclusive group members cap is value")
		}
		seen := make(map[string]struct{}, len(group))
		for j, field := range group {
			if !queryFields.has(field) {
				return ctx.at(i, j).fail(CodeInvalid, "lookup.exclusive references unknown query field value")
			}
			if _, duplicate := seen[field]; duplicate {
				return ctx.at(i, j).fail(CodeInvalid, "lookup.exclusive repeats query field value")
			}
			seen[field] = struct{}{}
		}
	}
	return nil
}

func validOrderMode(mode string) bool {
	switch mode {
	case "admitted_desc", "admitted_asc", "index", "primary_key":
		return true
	default:
		return false
	}
}

func validateOrder(ctx validationContext, lookup *Lookup, queryFields queryMembers, indexes map[string]Index) error {
	order := &lookup.Order
	if !validOrderMode(order.Mode) {
		return ctx.at("order", "mode").fail(CodeInvalid, "lookup.order.mode is invalid")
	}
	usesIndex := order.Mode == "index"
	usesTie := order.Mode != "primary_key"
	if lookup.OrderField != nil {
		if len(lookup.OrderField.Values) == 0 {
			return ctx.at("order_field", "values").fail(CodeInvalid, "order_field requires values")
		}
		if err := queryFields.add(lookup.OrderField.Field, "string"); err != nil {
			return ctx.at("order_field", "field").wrap(err)
		}
		for value, mode := range lookup.OrderField.Values {
			if value == "" || !validOrderMode(mode) {
				return ctx.at("order_field", "values").fail(CodeInvalid, "order_field has invalid mapping")
			}
			usesIndex = usesIndex || mode == "index"
			usesTie = usesTie || mode != "primary_key"
		}
	}
	if usesIndex {
		if order.Index == nil {
			return ctx.at("order", "index").fail(CodeInvalid, "index order requires lookup.order.index")
		}
		index, exists := indexes[*order.Index]
		if !exists || index.Mode == "multi" {
			return ctx.at("order", "index").fail(CodeInvalid, "lookup.order.index must name a declared non-multi index")
		}
	} else if order.Index != nil {
		return ctx.at("order", "index").fail(CodeInvalid, "lookup.order.index requires index order")
	}
	if !usesTie {
		if order.Tie != "" {
			return ctx.at("order", "tie").fail(CodeInvalid, "primary_key order has no tie")
		}
		return nil
	}
	if order.Tie == "" {
		order.Tie = "outpoint_display"
	}
	if order.Tie != "outpoint_display" && order.Tie != "primary_key_lex" {
		return ctx.at("order", "tie").fail(CodeInvalid, "lookup.order.tie is invalid")
	}
	return nil
}

// selectorJSONType is the JSON type a scalar selector over a capture declares.
func selectorJSONType(typ string) string {
	switch {
	case numericType(typ):
		return "integer"
	case stringType(typ), typ == "bytes", typ == "pubkey":
		return "string"
	default:
		return "json"
	}
}

func validateLegacy(ctx validationContext, legacy *Legacy, captures map[string]captureInfo) error {
	switch legacy.Metadata {
	case "omit":
		if len(legacy.Fields) != 0 {
			return ctx.at("fields").fail(CodeInvalid, "legacy metadata omit cannot declare fields")
		}
		return nil
	case "fields":
		if legacy.Fields == nil {
			return ctx.at("fields").fail(CodeInvalid, "legacy metadata fields requires a fields array")
		}
	default:
		return ctx.at("metadata").fail(CodeInvalid, "legacy.metadata must be omit or fields")
	}
	if len(legacy.Fields) > maxLegacyFields {
		return ctx.at("fields").fail(CodeCapExceeded, "legacy.fields cap is value")
	}
	seen := make(map[string]struct{}, len(legacy.Fields))
	for i, field := range legacy.Fields {
		fieldCtx := ctx.at("fields", i)
		if len(field.Name) > maxJSONKeyBytes {
			return fieldCtx.at("name").fail(CodeCapExceeded, "legacy field name cap is value bytes")
		}
		if _, duplicate := seen[field.Name]; duplicate {
			return fieldCtx.at("name").fail(CodeInvalid, "legacy field name value is duplicated")
		}
		seen[field.Name] = struct{}{}
		if count(field.Capture != nil, field.Literal != nil, field.Runtime != nil) != 1 {
			return fieldCtx.fail(CodeInvalid, "legacy field value must select capture, literal, or runtime source")
		}
		if field.Capture != nil {
			if _, exists := captures[*field.Capture]; !exists {
				return fieldCtx.at("capture").fail(CodeInvalid, "legacy field value references unknown capture value")
			}
			continue
		}
		if field.Runtime != nil {
			switch *field.Runtime {
			case LegacyRuntimeOutpoint, LegacyRuntimeAdmissionTime:
				continue
			default:
				return fieldCtx.at("runtime").fail(CodeInvalid, "legacy field value has unknown runtime source")
			}
		}
		if field.OmitIfAbsent {
			return fieldCtx.at("omit_if_absent").fail(CodeInvalid, "legacy literal field value cannot omit_if_absent")
		}
		if err := validateTypedLiteral(fieldCtx.at("literal"), *field.Literal, "", "legacy literal"); err != nil {
			return err
		}
	}
	return nil
}
