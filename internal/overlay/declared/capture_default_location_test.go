package declared

import "testing"

// An invalid hex default (unreachable through Parse, which rejects it first)
// reports where it is: the capture's default, not just the capture.
func TestBuildCapturesInvalidHexDefaultNamesItsLocation(t *testing.T) {
	for name, bad := range map[string]string{"not hex": "zz", "uppercase": "AB"} {
		t.Run(name, func(t *testing.T) {
			rule := Rule{Captures: CaptureSet{{Name: "value", Capture: Capture{
				Type: "bytes", Len: uint64Pointer(1), Optional: true,
				Default: &TypedLiteral{Hex: stringPointer(bad)},
			}}}}
			_, err := BuildCaptures(rule, []CaptureInput{{Present: false}})
			typed, ok := err.(*Error)
			if !ok || typed.Code != CodeInvalid {
				t.Fatalf("error = %#v, want *Error invalid", err)
			}
			if typed.Location != "captures[0].default" {
				t.Fatalf("location = %q, want captures[0].default", typed.Location)
			}
		})
	}
}
