package lookup

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
)

func (s *LookupService) parseQuery(body json.RawMessage) (parsedQuery, error) {
	return s.parseLookupQuery(body, false)
}

func (s *LookupService) parseLookupQuery(body json.RawMessage, complete bool) (parsedQuery, error) {
	query := parsedQuery{values: make(map[string]queryValue), order: s.declaration.Lookup.Order.Mode}
	if len(body) > maxQueryBytes {
		return query, invalidQuery()
	}
	trimmed := bytes.TrimSpace(body)
	if len(body) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return s.finishQuery(query, complete)
	}
	if len(trimmed) == 0 {
		return query, invalidQuery()
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return query, invalidQuery()
	}
	fields := s.queryFields()
	type member struct {
		field, typ string
		raw        json.RawMessage
	}
	var members []member
	for dec.More() {
		nameToken, tokenErr := dec.Token()
		name, ok := nameToken.(string)
		if tokenErr != nil || !ok {
			return query, invalidQuery()
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return query, invalidQuery()
		}
		field, typ, found := s.matchQueryField(name, fields)
		if complete {
			if paging := s.declaration.Lookup.Paging; found && paging != nil &&
				(field == paging.LimitField || field == paging.OffsetField) {
				return query, &Error{Code: CodePagingConflict, Message: PagingConflictText}
			}
			members = append(members, member{field, typ, raw})
			continue
		}
		if !found {
			if s.declaration.Lookup.UnknownFields == "refuse" {
				return query, invalidQuery()
			}
			continue
		}
		if err := applyQueryValue(query.values, field, typ, raw); err != nil {
			return query, err
		}
	}
	if token, err = dec.Token(); err != nil || token != json.Delim('}') {
		return query, invalidQuery()
	}
	if token, err = dec.Token(); err != io.EOF || token != nil {
		return query, invalidQuery()
	}
	for _, member := range members {
		if member.field == "" {
			if s.declaration.Lookup.UnknownFields == "refuse" {
				return query, invalidQuery()
			}
			continue
		}
		if err := applyQueryValue(query.values, member.field, member.typ, member.raw); err != nil {
			return query, err
		}
	}
	return s.finishQuery(query, complete)
}

func (s *LookupService) queryFields() map[string]string {
	fields := make(map[string]string)
	for _, selector := range s.declaration.Lookup.Selectors {
		fields[selector.Field] = selector.Type
		if selector.MultiModeField != nil {
			fields[*selector.MultiModeField] = "string"
		}
	}
	for _, ignored := range s.declaration.Lookup.IgnoredFields {
		fields[ignored.Field] = ignored.Type
	}
	if list := s.declaration.Lookup.ListAll; list != nil {
		fields[list.Field] = "string"
	}
	if order := s.declaration.Lookup.OrderField; order != nil {
		fields[order.Field] = "string"
	}
	if paging := s.declaration.Lookup.Paging; paging != nil {
		fields[paging.LimitField] = "integer"
		fields[paging.OffsetField] = "integer"
	}
	return fields
}

func (s *LookupService) matchQueryField(member string, fields map[string]string) (string, string, bool) {
	if typ, ok := fields[member]; ok {
		return member, typ, true
	}
	match := s.declaration.MemberMatch
	if match == "" {
		match = "exact"
	}
	for field, typ := range fields {
		if match.Matches(member, field) {
			return field, typ, true
		}
	}
	return "", "", false
}

func applyQueryValue(values map[string]queryValue, field, typ string, raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if typ == "json" || typ == "array" {
			values[field] = queryValue{}
		}
		return nil
	}
	switch typ {
	case "string":
		var value string
		if json.Unmarshal(trimmed, &value) != nil {
			return invalidQuery()
		}
	case "integer":
		if _, ok := queryInteger(trimmed); !ok {
			return invalidQuery()
		}
	case "array":
		if len(trimmed) == 0 || trimmed[0] != '[' {
			return invalidQuery()
		}
	case "json":
		if !json.Valid(trimmed) {
			return invalidQuery()
		}
	default:
		return invalidQuery()
	}
	values[field] = queryValue{set: true, raw: bytes.Clone(trimmed)}
	return nil
}

func queryInteger(raw []byte) (int64, bool) {
	if len(raw) == 0 || bytes.ContainsAny(raw, ".eE+") {
		return 0, false
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return value, err == nil
}

func queryString(value queryValue) (string, bool) {
	if !value.set {
		return "", false
	}
	var text string
	if json.Unmarshal(value.raw, &text) != nil {
		return "", false
	}
	return text, true
}

func (s *LookupService) finishQuery(query parsedQuery, complete bool) (parsedQuery, error) {
	if order := s.declaration.Lookup.OrderField; order != nil {
		if value, ok := queryString(query.values[order.Field]); ok {
			mode, exists := order.Values[value]
			if !exists {
				return query, invalidQuery()
			}
			query.order = mode
		}
	}
	paging := s.declaration.Lookup.Paging
	if paging == nil || complete {
		return query, nil
	}
	limit := int64(paging.Default)
	if value := query.values[paging.LimitField]; value.set {
		limit, _ = queryInteger(value.raw)
	}
	offset := int64(0)
	if value := query.values[paging.OffsetField]; value.set {
		offset, _ = queryInteger(value.raw)
	}
	if paging.Coerce == "clamp" {
		if limit <= 0 {
			limit = int64(paging.Default)
		} else if uint64(limit) > paging.Max {
			limit = int64(paging.Max)
		}
		if offset < 0 {
			offset = 0
		}
	} else if limit <= 0 || uint64(limit) > paging.Max || offset < 0 {
		return query, invalidQuery()
	}
	query.limit, query.offset = uint64(limit), uint64(offset)
	return query, nil
}
