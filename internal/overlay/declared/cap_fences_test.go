package declared

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReviewFenceCapRows(t *testing.T) {
	t.Run("maxJSONKeyBytes", func(t *testing.T) {
		members := queryMembers{}
		if err := members.add(strings.Repeat("k", 64), "string"); err != nil {
			t.Fatalf("at cap: %v", err)
		}
		if err := members.add(strings.Repeat("q", 65), "string"); err == nil {
			t.Fatal("over cap accepted")
		}
	})
	t.Run("maxCaptureJSON", func(t *testing.T) {
		literal := func(size int) TypedLiteral {
			raw := json.RawMessage("\"" + strings.Repeat("x", size-2) + "\"")
			return TypedLiteral{JSON: raw}
		}
		if err := validateTypedLiteral(validationRoot(), literal(16<<10), "json_any", "default"); err != nil {
			t.Fatalf("at cap: %v", err)
		}
		if err := validateTypedLiteral(validationRoot(), literal((16<<10)+1), "json_any", "default"); err == nil || errorCode(err) != CodeCapExceeded {
			t.Fatalf("over cap error=%v", err)
		}
	})
	t.Run("maxCaptureJSONDepth", func(t *testing.T) {
		nested := func(depth int) []byte {
			return []byte(strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth))
		}
		if _, err := scanJSONFragment(nested(8), maxCaptureJSONDepth); err != nil {
			t.Fatalf("at cap: %v", err)
		}
		if _, err := scanJSONFragment(nested(9), maxCaptureJSONDepth); err == nil || errorCode(err) != CodeCapExceeded {
			t.Fatalf("over cap error=%v", err)
		}
	})
	t.Run("maxDelimiterBytes", func(t *testing.T) {
		parse := func(size int) error {
			_, err := parseMemberEdit(t, func(root map[string]any) {
				delimited := at(memberCaptures(root), "key_text", "from", "delimited").(map[string]any)
				delimited["start_hex"] = strings.Repeat("00", size)
			})
			return err
		}
		if err := parse(64); err != nil {
			t.Fatalf("at cap: %v", err)
		}
		if err := parse(65); err == nil || errorCode(err) != CodeCapExceeded {
			t.Fatalf("over cap error=%v", err)
		}
	})
}
