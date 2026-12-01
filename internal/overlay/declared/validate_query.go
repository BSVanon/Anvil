package declared

// validateQueryPolicy checks the query members other than selectors: unknown
// and ignored members, list_all, order, paging, expiry, and exclusive groups.
func validateQueryPolicy(lookup *Lookup, queryFields queryMembers, indexes map[string]Index, captures map[string]captureInfo) error {
	if lookup.UnknownFields == "" {
		lookup.UnknownFields = "refuse"
	}
	if lookup.UnknownFields != "refuse" && lookup.UnknownFields != "ignore" {
		return fail(CodeInvalid, "lookup.unknown_fields must be refuse or ignore")
	}
	if len(lookup.IgnoredFields) > maxIgnoredFields {
		return fail(CodeCapExceeded, "lookup.ignored_fields cap is %d", maxIgnoredFields)
	}
	for _, field := range lookup.IgnoredFields {
		if err := queryFields.add(field.Field, field.Type); err != nil {
			return err
		}
	}
	if lookup.ListAll != nil {
		if lookup.ListAll.Value == "" {
			return fail(CodeInvalid, "lookup.list_all value is required")
		}
		if lookup.ListAll.Mode == "" {
			lookup.ListAll.Mode = "bypass"
		}
		if lookup.ListAll.Mode != "bypass" && lookup.ListAll.Mode != "ignore" {
			return fail(CodeInvalid, "lookup.list_all mode must be bypass or ignore")
		}
		if err := queryFields.add(lookup.ListAll.Field, "string"); err != nil {
			return err
		}
	}
	if err := validateOrder(lookup, queryFields, indexes); err != nil {
		return err
	}
	if lookup.Paging != nil {
		if err := validatePaging(lookup.Paging, queryFields); err != nil {
			return err
		}
	}
	if lookup.HideExpired != nil {
		capture, exists := captures[lookup.HideExpired.Capture]
		if !exists || !numericType(capture.typ) {
			return fail(CodeInvalid, "hide_expired requires a numeric capture")
		}
		if lookup.HideExpired.Unit != "unix_seconds" {
			return fail(CodeInvalid, "hide_expired.unit must be unix_seconds")
		}
	}
	return validateExclusive(lookup.Exclusive, queryFields)
}

func validatePaging(paging *Paging, queryFields queryMembers) error {
	if paging.LimitField == paging.OffsetField {
		return fail(CodeInvalid, "paging requires distinct limit_field and offset_field")
	}
	if paging.Max == 0 || paging.Max > maxPaging {
		return fail(CodeCapExceeded, "paging.max cap is %d", maxPaging)
	}
	if paging.Default > paging.Max {
		return fail(CodeInvalid, "paging.default exceeds paging.max")
	}
	if paging.Coerce == "" {
		paging.Coerce = "refuse"
	}
	if paging.Coerce != "refuse" && paging.Coerce != "clamp" {
		return fail(CodeInvalid, "paging.coerce must be refuse or clamp")
	}
	for _, field := range []string{paging.LimitField, paging.OffsetField} {
		if err := queryFields.add(field, "integer"); err != nil {
			return err
		}
	}
	return nil
}

func validateExclusive(groups [][]string, queryFields queryMembers) error {
	if len(groups) > maxExclusiveGroups {
		return fail(CodeCapExceeded, "lookup.exclusive groups cap is %d", maxExclusiveGroups)
	}
	for i, group := range groups {
		if len(group) < 2 {
			return fail(CodeInvalid, "lookup.exclusive group %d requires at least two fields", i)
		}
		if len(group) > maxExclusiveMembers {
			return fail(CodeCapExceeded, "lookup.exclusive group members cap is %d", maxExclusiveMembers)
		}
		seen := make(map[string]struct{}, len(group))
		for _, field := range group {
			if !queryFields.has(field) {
				return fail(CodeInvalid, "lookup.exclusive references unknown query field %q", field)
			}
			if _, duplicate := seen[field]; duplicate {
				return fail(CodeInvalid, "lookup.exclusive repeats query field %q", field)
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

func validateOrder(lookup *Lookup, queryFields queryMembers, indexes map[string]Index) error {
	order := &lookup.Order
	if !validOrderMode(order.Mode) {
		return fail(CodeInvalid, "lookup.order.mode is invalid")
	}
	usesIndex := order.Mode == "index"
	usesTie := order.Mode != "primary_key"
	if lookup.OrderField != nil {
		if len(lookup.OrderField.Values) == 0 {
			return fail(CodeInvalid, "order_field requires values")
		}
		if err := queryFields.add(lookup.OrderField.Field, "string"); err != nil {
			return err
		}
		for value, mode := range lookup.OrderField.Values {
			if value == "" || !validOrderMode(mode) {
				return fail(CodeInvalid, "order_field has invalid mapping")
			}
			usesIndex = usesIndex || mode == "index"
			usesTie = usesTie || mode != "primary_key"
		}
	}
	if usesIndex {
		if order.Index == nil {
			return fail(CodeInvalid, "index order requires lookup.order.index")
		}
		index, exists := indexes[*order.Index]
		if !exists || index.Mode == "multi" {
			return fail(CodeInvalid, "lookup.order.index must name a declared non-multi index")
		}
	} else if order.Index != nil {
		return fail(CodeInvalid, "lookup.order.index requires index order")
	}
	if !usesTie {
		if order.Tie != "" {
			return fail(CodeInvalid, "primary_key order has no tie")
		}
		return nil
	}
	if order.Tie == "" {
		order.Tie = "outpoint_display"
	}
	if order.Tie != "outpoint_display" && order.Tie != "primary_key_lex" {
		return fail(CodeInvalid, "lookup.order.tie is invalid")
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

func validateLegacy(legacy *Legacy, captures map[string]captureInfo) error {
	switch legacy.Metadata {
	case "omit":
		if len(legacy.Fields) != 0 {
			return fail(CodeInvalid, "legacy metadata omit cannot declare fields")
		}
		return nil
	case "fields":
		if legacy.Fields == nil {
			return fail(CodeInvalid, "legacy metadata fields requires a fields array")
		}
	default:
		return fail(CodeInvalid, "legacy.metadata must be omit or fields")
	}
	if len(legacy.Fields) > maxLegacyFields {
		return fail(CodeCapExceeded, "legacy.fields cap is %d", maxLegacyFields)
	}
	seen := make(map[string]struct{}, len(legacy.Fields))
	for i, field := range legacy.Fields {
		if len(field.Name) > maxJSONKeyBytes {
			return fail(CodeCapExceeded, "legacy field name cap is %d bytes", maxJSONKeyBytes)
		}
		if _, duplicate := seen[field.Name]; duplicate {
			return fail(CodeInvalid, "legacy field name %q is duplicated", field.Name)
		}
		seen[field.Name] = struct{}{}
		if (field.Capture == nil) == (field.Literal == nil) {
			return fail(CodeInvalid, "legacy field %d must select capture or literal", i)
		}
		if field.Capture != nil {
			if _, exists := captures[*field.Capture]; !exists {
				return fail(CodeInvalid, "legacy field %q references unknown capture %q", field.Name, *field.Capture)
			}
			continue
		}
		if field.OmitIfAbsent {
			return fail(CodeInvalid, "legacy literal field %q cannot omit_if_absent", field.Name)
		}
		if err := validateTypedLiteral(*field.Literal, "", "legacy literal"); err != nil {
			return err
		}
	}
	return nil
}
