package topics_test

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

// These tests observe how the compiled offer metadata parser treats JSON
// terms and push opcodes. They moved here from the declared package so that
// declared tests import neither topics nor lookups.

func TestCompiledTypedRecordVectors(t *testing.T) {
	tests := []struct {
		name, terms, maker string
		accepted           bool
	}{
		{"top-level null", `null`, "", true},
		{"top-level array", `[]`, "", false},
		{"top-level string", `"value"`, "", false},
		{"top-level number", `1`, "", false},
		{"wrong maker type", `{"maker":1}`, "", false},
		{"null fields keep zero values", `{"maker":null,"refundHeight":null,"offering":null}`, "", true},
		{"fractional integer", `{"refundHeight":1.5}`, "", false},
		{"exponent integer", `{"refundHeight":1e0}`, "", false},
		{"out-of-range integer", `{"refundHeight":9223372036854775808}`, "", false},
		{"case-insensitive key", `{"MAKER":"upper"}`, "upper", true},
		{"last duplicate wins", `{"maker":"first","maker":"last"}`, "last", true},
		{"unknown key ignored", `{"unknown":true}`, "", true},
		{"trailing data", `{} {}`, "", false},
		{"surrounding whitespace", " \n{\"maker\":\"spaced\"}\t", "spaced", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entry := topics.ParseDEXSwapMetadata(compiledRecordScript([]byte(test.terms)))
			if (entry != nil) != test.accepted {
				t.Fatalf("accepted=%v, want %v", entry != nil, test.accepted)
			}
			if entry != nil && entry.Maker != test.maker {
				t.Fatalf("maker=%q, want %q", entry.Maker, test.maker)
			}
		})
	}
}

func TestCompiledOpReturnPushVectors(t *testing.T) {
	protocol := []byte(topics.DEXSwapProtocol)
	accepted := []byte{0x00, 0x6a, 0x4c, byte(len(protocol))}
	accepted = append(accepted, protocol...)
	accepted = append(accepted, 0x4d, 0x01, 0x00, byte(topics.DEXSwapVersion))
	accepted = append(accepted, 0x4c, 0x02, '{', '}', 0x00, 0x4f, 0x4e, 0x51)
	if entry := topics.ParseDEXSwapMetadata(accepted); entry == nil {
		t.Fatal("compiled parser refused nonminimal PUSHDATA1/PUSHDATA2 or ignored tail")
	}

	for name, opcode := range map[string]byte{
		"PUSHDATA4":  0x4e,
		"OP_1NEGATE": 0x4f,
		"OP_1":       0x51,
		"OP_16":      0x60,
	} {
		t.Run(name, func(t *testing.T) {
			script := []byte{0x00, 0x6a, opcode}
			script = append(script, compiledRecordScript([]byte(`{}`))[2:]...)
			if entry := topics.ParseDEXSwapMetadata(script); entry != nil {
				t.Fatal("compiled parser treated opcode as a data push")
			}
		})
	}
}

func compiledRecordScript(terms []byte) []byte {
	script := []byte{0x00, 0x6a}
	script = appendTestPush(script, []byte(topics.DEXSwapProtocol))
	script = appendTestPush(script, []byte{topics.DEXSwapVersion})
	return appendTestPush(script, terms)
}

func appendTestPush(script, value []byte) []byte {
	if len(value) <= 0x4b {
		script = append(script, byte(len(value)))
	} else {
		script = append(script, 0x4c, byte(len(value)))
	}
	return append(script, value...)
}
