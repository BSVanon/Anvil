package declared

import "testing"

func editCapture(name string, edit func(map[string]any)) func(map[string]any) {
	return func(d map[string]any) { edit(memberCaptures(d)[name].(map[string]any)) }
}

func editAdmit(edit func(map[string]any)) func(map[string]any) {
	return func(d map[string]any) { edit(memberRule(d)["admit"].(map[string]any)) }
}

func editOrder(order map[string]any) func(map[string]any) {
	return func(d map[string]any) { memberLookup(d)["order"] = order }
}

// withTagIndex adds a json capture and a multi index over it.
func withTagIndex(d map[string]any) {
	memberCaptures(d)["body_tags"] = map[string]any{
		"from": map[string]any{"capture": "body", "json_path": []any{"detail"}},
		"type": "json", "optional": true,
	}
	lookup := memberLookup(d)
	lookup["indexes"] = append(lookup["indexes"].([]any), map[string]any{
		"name": "by_tag", "capture": "body_tags", "mode": "multi",
	})
}

func TestLeadingZerosKnob(t *testing.T) {
	setZeros := func(value any) func(map[string]any) {
		return editCapture("body_count", func(c map[string]any) {
			if value == nil {
				delete(c, "leading_zeros")
				return
			}
			c["leading_zeros"] = value
		})
	}
	runMemberEdits(t, []memberEdit{
		{"refuse", setZeros("refuse"), ""},
		{"allow", setZeros("allow"), ""},
		{"missing", setZeros(nil), "leading_zeros must be allow or refuse"},
		{"invalid", setZeros("strip"), "leading_zeros must be allow or refuse"},
		{"uint_text", editCapture("body_count", func(c map[string]any) {
			c["type"] = "uint_text"
			c["from"] = map[string]any{"field": 0}
			delete(c, "optional")
		}), ""},
		{"forbidden on text", editCapture("body_owner", func(c map[string]any) {
			c["leading_zeros"] = "allow"
		}), "leading_zeros requires uint_string or uint_text"},
	})
}

func TestDelimitedSearchKnob(t *testing.T) {
	setSearch := func(value any) func(map[string]any) {
		return editCapture("key_text", func(c map[string]any) {
			delimited := at(c, "from", "delimited").(map[string]any)
			if value == nil {
				delete(delimited, "search")
				return
			}
			delimited["search"] = value
		})
	}
	runMemberEdits(t, []memberEdit{
		{"hex_text", setSearch("hex_text"), ""},
		{"bytes", setSearch("bytes"), ""},
		{"missing", setSearch(nil), "delimited search must be bytes or hex_text"},
		{"invalid", setSearch("text"), "delimited search must be bytes or hex_text"},
	})
}

func TestAdmitTargetKnobs(t *testing.T) {
	runMemberEdits(t, []memberEdit{
		{"spendable", nil, ""},
		{"not op_return", editAdmit(func(a map[string]any) {
			delete(a, "target_spendable")
			a["target_not_op_return"] = true
		}), ""},
		{"both", editAdmit(func(a map[string]any) {
			a["target_not_op_return"] = true
		}), "exactly one of target_not_op_return or target_spendable"},
		{"neither", editAdmit(func(a map[string]any) {
			delete(a, "target_spendable")
		}), "exactly one of target_not_op_return or target_spendable"},
		{"self with spendable", editAdmit(func(a map[string]any) {
			a["output"] = "self"
			delete(a, "offset")
		}), "self admit cannot have offset fields"},
	})
}

func TestHash160KeyWidth(t *testing.T) {
	setKey := func(length float64) func(map[string]any) {
		return editCapture("key", func(c map[string]any) { c["len"] = length })
	}
	runMemberEdits(t, []memberEdit{
		{"bytes 33", setKey(33), ""},
		{"bytes 32", setKey(32), "exactly 33-byte bytes capture"},
		{"bytes 65", setKey(65), "exactly 33-byte bytes capture"},
		{"pubkey", editCapture("key", func(c map[string]any) {
			c["type"] = "pubkey"
			delete(c, "len")
		}), ""},
	})
}

func TestTypedRecordReadsBytesOnly(t *testing.T) {
	runMemberEdits(t, []memberEdit{
		{"from json_path", func(d map[string]any) {
			memberCaptures(d)["body_inner"] = map[string]any{
				"from": map[string]any{"capture": "body", "json_path": []any{"detail"}},
				"type": "typed_record", "fields": typedFields("inner"),
			}
		}, "typed_record cannot read a json_path value"},
		{"from field", func(d map[string]any) {
			memberCaptures(d)["key_record"] = map[string]any{
				"from": map[string]any{"field": 1}, "type": "typed_record", "fields": typedFields("inner"),
			}
		}, ""},
	})
}

func TestOrderKnobs(t *testing.T) {
	runMemberEdits(t, []memberEdit{
		{"primary_key", editOrder(map[string]any{"mode": "primary_key"}), ""},
		{"primary_key with tie", editOrder(map[string]any{"mode": "primary_key", "tie": "outpoint_display"}),
			"primary_key order has no tie"},
		{"admitted with tie", editOrder(map[string]any{"mode": "admitted_desc", "tie": "primary_key_lex"}), ""},
		{"admitted default tie", editOrder(map[string]any{"mode": "admitted_asc"}), ""},
		{"index", editOrder(map[string]any{"mode": "index", "index": "by_owner"}), ""},
		{"index without index", editOrder(map[string]any{"mode": "index"}),
			"index order requires lookup.order.index"},
		{"index unknown", editOrder(map[string]any{"mode": "index", "index": "by_nothing"}),
			"must name a declared non-multi index"},
		{"index on multi", func(d map[string]any) {
			withTagIndex(d)
			editOrder(map[string]any{"mode": "index", "index": "by_tag"})(d)
		}, "must name a declared non-multi index"},
		{"index with other mode", editOrder(map[string]any{"mode": "admitted_desc", "index": "by_owner"}),
			"lookup.order.index requires index order"},
		{"invalid mode", editOrder(map[string]any{"mode": "newest"}), "lookup.order.mode is invalid"},
	})
}

func TestMultiSelectorType(t *testing.T) {
	multi := func(typ string) func(map[string]any) {
		return func(d map[string]any) {
			withTagIndex(d)
			lookup := memberLookup(d)
			lookup["selectors"] = append(lookup["selectors"].([]any), map[string]any{
				"field": "tags", "type": typ, "index": "by_tag", "multi": "all", "multi_mode_field": "tag_mode",
			})
		}
	}
	runMemberEdits(t, []memberEdit{
		{"array", multi("array"), ""},
		{"string", multi("string"), "multi selector type must be array"},
		{"mode field folds onto selector", func(d map[string]any) {
			multi("array")(d)
			at(memberLookup(d), "selectors", 1).(map[string]any)["multi_mode_field"] = "TAGS"
		}, "under case folding"},
	})
}
