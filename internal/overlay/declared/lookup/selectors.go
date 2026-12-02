package lookup

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func (s *LookupService) resolveSelectors(query parsedQuery) ([]resolvedSelector, bool, error) {
	if s.exclusiveConflict(query) {
		return nil, false, invalidQuery()
	}
	if s.listBypasses(query) {
		return nil, false, nil
	}
	if err := s.validateSelectorValueCount(query); err != nil {
		return nil, false, err
	}
	effective := make([]declared.Selector, 0, len(s.declaration.Lookup.Selectors))
	groups := make(map[string]bool)
	for _, selector := range s.declaration.Lookup.Selectors {
		if !selectorPresent(query.values[selector.Field], selector) {
			continue
		}
		if s.declaration.Lookup.Combine == "first" && len(effective) > 0 {
			continue
		}
		if selector.FirstGroup != nil {
			if groups[*selector.FirstGroup] {
				continue
			}
			groups[*selector.FirstGroup] = true
		}
		effective = append(effective, selector)
	}
	if len(effective) == 0 && *s.declaration.Lookup.RequireSelector {
		return nil, false, invalidQuery()
	}
	resolved := make([]resolvedSelector, 0, len(effective))
	probing := false
	for _, selector := range effective {
		item, err := s.resolveSelector(query, selector)
		if err != nil {
			return nil, false, err
		}
		if selector.Match == "exact" {
			probing = true
		}
		resolved = append(resolved, item)
	}
	return resolved, probing, nil
}

func (s *LookupService) resolveSelector(query parsedQuery, selector declared.Selector) (resolvedSelector, error) {
	result := resolvedSelector{selector: selector}
	value := query.values[selector.Field]
	if selector.Outpoint != nil {
		text, _ := queryString(value)
		if selector.Trim == "unicode_space" {
			text = strings.TrimSpace(text)
		}
		result.outpoint = outpointPrimary(text, selector.OutpointForms)
		return result, nil
	}
	index := s.findIndex(*selector.Index)
	if index == nil {
		return result, invalidQuery()
	}
	capture, ok := s.findCapture(index.Capture)
	if !ok {
		return result, invalidQuery()
	}
	keys, err := declared.SelectorKeys(capture, s.declaration.MemberMatch, value.raw, index.Mode,
		selector.Trim, selector.Presence, selector.Normalize)
	if err != nil {
		return result, invalidQuery()
	}
	result.index = index
	result.keys = keys
	if selector.Match == "unicode_equal_fold" && len(keys) == 1 {
		result.foldKey = keys[0]
	}
	if selector.Multi != nil {
		result.multi = *selector.Multi
		if mode, present := queryString(query.values[*selector.MultiModeField]); present {
			if mode != "all" && mode != "any" {
				return result, invalidQuery()
			}
			result.multi = mode
		}
	}
	return result, nil
}

func (s *LookupService) validateSelectorValueCount(query parsedQuery) error {
	total := 0
	for _, selector := range s.declaration.Lookup.Selectors {
		value := query.values[selector.Field]
		if !selectorPresent(value, selector) {
			continue
		}
		count := 1
		if selector.Multi != nil {
			var values []json.RawMessage
			if json.Unmarshal(value.raw, &values) != nil || len(values) > 64 {
				return invalidQuery()
			}
			count = len(values)
		}
		total += count
		if total > maxQueryValues {
			return invalidQuery()
		}
	}
	return nil
}

func (s *LookupService) exclusiveConflict(query parsedQuery) bool {
	for _, group := range s.declaration.Lookup.Exclusive {
		present := 0
		for _, field := range group {
			if s.queryFieldPresent(query, field) {
				present++
			}
		}
		if present > 1 {
			return true
		}
	}
	return false
}

func (s *LookupService) queryFieldPresent(query parsedQuery, field string) bool {
	for _, selector := range s.declaration.Lookup.Selectors {
		if selector.Field == field {
			return selectorPresent(query.values[field], selector)
		}
	}
	return query.values[field].set
}

func (s *LookupService) listBypasses(query parsedQuery) bool {
	list := s.declaration.Lookup.ListAll
	if list == nil || list.Mode != "bypass" {
		return false
	}
	value, ok := queryString(query.values[list.Field])
	return ok && value == list.Value
}

func selectorPresent(value queryValue, selector declared.Selector) bool {
	if !value.set {
		return false
	}
	if selector.Type != "string" || selector.Presence != "nonempty" {
		return true
	}
	text, ok := queryString(value)
	if !ok {
		return false
	}
	if selector.Trim == "unicode_space" {
		text = strings.TrimSpace(text)
	}
	return text != ""
}

func outpointPrimary(text string, forms []string) []byte {
	for _, form := range forms {
		separator := "_"
		if form == "dot" {
			separator = "."
		}
		parts := strings.Split(text, separator)
		if len(parts) != 2 || len(parts[0]) != 64 {
			continue
		}
		if _, err := hex.DecodeString(parts[0]); err != nil {
			continue
		}
		vout, err := strconv.ParseUint(parts[1], 10, 32)
		if err != nil || strconv.FormatUint(vout, 10) != parts[1] {
			continue
		}
		return []byte(strings.ToLower(parts[0]) + ":" + parts[1])
	}
	return nil
}

func (s *LookupService) findIndex(name string) *declared.Index {
	for i := range s.declaration.Lookup.Indexes {
		if s.declaration.Lookup.Indexes[i].Name == name {
			return &s.declaration.Lookup.Indexes[i]
		}
	}
	return nil
}

func (s *LookupService) findCapture(name string) (declared.Capture, bool) {
	for _, rule := range s.declaration.Admission.Rules {
		for _, capture := range rule.Captures {
			if capture.Name == name {
				return capture.Capture, true
			}
		}
	}
	return declared.Capture{}, false
}

func sameKey(a, b []byte) bool { return bytes.Equal(a, b) }
