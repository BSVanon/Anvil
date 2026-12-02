package admission

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

type typescriptBRC42Fixture struct {
	Name              string            `json:"name"`
	ScriptHex         string            `json:"script_hex"`
	IdentityPublicKey string            `json:"identity_public_key"`
	Protocol          []json.RawMessage `json:"protocol"`
	KeyID             string            `json:"key_id"`
	FieldRange        []int             `json:"field_range"`
	Signature         string            `json:"signature"`
	Counterparty      string            `json:"counterparty"`
}

func TestTypeScriptBRC42Fixtures(t *testing.T) {
	for _, fixture := range loadTypeScriptFixtures(t) {
		fixture := fixture
		t.Run(fixture.Name, func(t *testing.T) {
			scriptBytes := fixtureScript(t, fixture)
			matched, ok := matchPushDrop(scriptBytes, declared.FieldScript{FieldsMin: 3, FieldsMax: 3})
			if !ok {
				t.Fatal("TypeScript PushDrop fixture did not decode")
			}
			identity := decodeFixtureHex(t, fixture.IdentityPublicKey)
			signature := decodeFixtureHex(t, fixture.Signature)
			if !slices.Equal(matched.fields[0], identity) || !slices.Equal(matched.fields[2], signature) {
				t.Fatalf("fixture public fields differ from decoded script")
			}
			manager := NewTopicManager(minimalDeclaration(typescriptFixtureRule(t, fixture)))
			assertFixtureAdmission(t, manager, scriptBytes, true)
			assertFixtureAdmission(t, manager, mutateFixtureField(t, scriptBytes, signature), false)
			assertFixtureAdmission(t, manager, mutateFixtureField(t, scriptBytes, matched.fields[1]), false)
		})
	}
}

func loadTypeScriptFixtures(tb testing.TB) []typescriptBRC42Fixture {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "brc42_typescript.json"))
	if err != nil {
		tb.Fatal(err)
	}
	var fixtures []typescriptBRC42Fixture
	if err := json.Unmarshal(data, &fixtures); err != nil {
		tb.Fatal(err)
	}
	return fixtures
}

func typescriptFixtureRule(tb testing.TB, fixture typescriptBRC42Fixture) declared.Rule {
	tb.Helper()
	if len(fixture.Protocol) != 2 {
		tb.Fatal("fixture protocol must have two elements")
	}
	var security int
	var protocolName string
	if json.Unmarshal(fixture.Protocol[0], &security) != nil || json.Unmarshal(fixture.Protocol[1], &protocolName) != nil {
		tb.Fatal("fixture protocol is malformed")
	}
	fieldZero, fieldOne, lastField := 0, 1, -1
	identity, payload, signature := "identity", "payload", "signature"
	identityLength := uint64(33)
	derived := true
	counterparty := declared.CounterpartyRef{Anyone: fixture.Counterparty == "anyone"}
	if !counterparty.Anyone {
		counterparty.Capture = identity
	}
	return declared.Rule{
		Name:   fixture.Name,
		Script: declared.Script{PushDrop: &declared.FieldScript{FieldsMin: 3, FieldsMax: 3}},
		Captures: declared.CaptureSet{
			{Name: identity, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldZero}, Type: "pubkey", Len: &identityLength}},
			{Name: payload, Capture: declared.Capture{From: declared.CaptureSource{Field: &fieldOne}, Type: "bytes"}},
			{Name: signature, Capture: declared.Capture{From: declared.CaptureSource{Field: &lastField}, Type: "bytes"}},
		},
		Checks: []declared.Check{{
			Op: "brc42_signature",
			Protocol: &declared.ProtocolRef{Literal: &declared.ProtocolLiteral{
				SecurityLevel: security, Name: protocolName,
			}},
			KeyID:                   &declared.StringRef{Str: &fixture.KeyID},
			Counterparty:            &counterparty,
			Data:                    &declared.SignedFieldRange{Fields: fixture.FieldRange},
			Signature:               &signature,
			DerivedKeyEqualsLocking: &derived,
		}},
		Admit: declared.Admit{Output: "self"},
	}
}

func fixtureScript(tb testing.TB, fixture typescriptBRC42Fixture) []byte {
	tb.Helper()
	return decodeFixtureHex(tb, fixture.ScriptHex)
}

func decodeFixtureHex(tb testing.TB, value string) []byte {
	tb.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		tb.Fatal(err)
	}
	return decoded
}

func mutateFixtureField(tb testing.TB, scriptBytes, field []byte) []byte {
	tb.Helper()
	mutated := bytes.Clone(scriptBytes)
	offset := bytes.Index(mutated, field)
	if offset < 0 || len(field) == 0 {
		tb.Fatal("fixture field is absent from script")
	}
	mutated[offset+len(field)-1] ^= 1
	return mutated
}

func assertFixtureAdmission(t *testing.T, manager *TopicManager, scriptBytes []byte, want bool) {
	t.Helper()
	_, admitted, err := manager.Extract(context.Background(), transactionWithScripts(scriptBytes), 0)
	if err != nil || admitted != want {
		t.Fatalf("admitted = %v, err = %v; want %v", admitted, err, want)
	}
}
