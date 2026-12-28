package doctor

import "testing"

func TestOpaqueIDBoundary(t *testing.T) {
	schema := FieldSchema{Type: FieldType("opaque_id")}
	const valid = "0123456789abcdef"
	if got, ok := sanitizeTypedField(schema, valid); !ok || got != valid {
		t.Fatalf("valid opaque ID returned %v, %v", got, ok)
	}
	for _, invalid := range []any{"0123456789ABCDEF", valid[:15], valid + "0", "0x" + valid[:14], "", valid + "\n", 123} {
		if _, ok := sanitizeTypedField(schema, invalid); ok {
			t.Fatalf("accepted invalid opaque ID %q", invalid)
		}
	}
}

func TestAlertKeyDerivation(t *testing.T) {
	const want = "d01c4f4043d3169b"
	if got := AlertKey("site", "one.example"); got != want {
		t.Fatalf("alert key = %q, want %q", got, want)
	}
	if AlertKey("other", "one.example") == want || AlertKey("site", "two.example") == want {
		t.Fatal("different kinds and subjects must have different keys")
	}
}

func TestAlertEpochUsesDoctorIntegers(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  uint64
	}{
		{int(1), 1}, {int32(2), 2}, {int64(3), 3}, {uint(4), 4}, {uint32(5), 5},
		{^uint64(0), ^uint64(0)}, {float64(6), 6}, {float64(1<<53) + 2, 0},
		{float64(1.5), 0}, {int(-1), 0}, {"7", 0}, {nil, 0},
	} {
		row := Result{Fields: map[string]any{"alert_epoch": tc.value}}
		if got := row.AlertEpoch(); got != tc.want {
			t.Errorf("epoch %v (%T) = %d, want %d", tc.value, tc.value, got, tc.want)
		}
	}
}
