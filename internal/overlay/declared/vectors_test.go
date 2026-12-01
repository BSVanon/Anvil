package declared

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
)

var vectorTxidRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// intendedBoundNames reads the entry names from the package documentation's
// "Intended bounds" section: each entry's text before its first ". ".
func intendedBoundNames(t *testing.T) map[string]bool {
	t.Helper()
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	inSection := false
	for _, line := range strings.Split(string(source), "\n") {
		switch {
		case line == "// # Intended bounds":
			inSection = true
		case inSection && strings.HasPrefix(line, "// # "):
			inSection = false
		case inSection && strings.HasPrefix(line, "//   - "):
			entry := strings.TrimPrefix(line, "//   - ")
			name, _, found := strings.Cut(entry, ". ")
			if !found {
				t.Fatalf("bound entry without a name: %q", line)
			}
			names[name] = true
		}
	}
	if len(names) == 0 {
		t.Fatal("doc.go names no intended bounds")
	}
	return names
}

func decodeAnswer(t *testing.T, where string, raw json.RawMessage) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("%s: %v", where, err)
	}
	return value
}

func checkAdmissionAnswer(t *testing.T, where string, answer any, outputs int, fieldNames []string) {
	t.Helper()
	object, ok := answer.(map[string]any)
	if !ok {
		t.Fatalf("%s: admission answer is not an object", where)
	}
	admitted, ok := object["admitted"].([]any)
	if !ok {
		t.Fatalf("%s: admitted is not a list", where)
	}
	var keys []string
	previous := -1
	for _, value := range admitted {
		number, ok := value.(json.Number)
		position, err := strconv.Atoi(string(number))
		if !ok || err != nil || position <= previous || position >= outputs {
			t.Fatalf("%s: admitted %v is not an ascending list of output positions", where, admitted)
		}
		previous = position
		keys = append(keys, strconv.Itoa(position))
	}
	fields, _ := object["fields"].(map[string]any)
	if len(object) != 1+boolInt(object["fields"] != nil) || (len(admitted) == 0) != (object["fields"] == nil) {
		t.Fatalf("%s: admission answer members %v", where, object)
	}
	var fieldKeys []string
	for key, projection := range fields {
		fieldKeys = append(fieldKeys, key)
		members, ok := projection.(map[string]any)
		if !ok {
			t.Fatalf("%s: fields[%s] is not an object", where, key)
		}
		for member := range members {
			if !slices.Contains(fieldNames, member) {
				t.Fatalf("%s: fields[%s] has unlisted member %q", where, key, member)
			}
		}
	}
	sort.Strings(keys)
	sort.Strings(fieldKeys)
	if !slices.Equal(keys, fieldKeys) {
		t.Fatalf("%s: fields keys %v, admitted %v", where, fieldKeys, keys)
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func checkQueryAnswer(t *testing.T, where string, answer any, test differential.Case) {
	t.Helper()
	object, ok := answer.(map[string]any)
	if !ok || len(object) != 1 {
		t.Fatalf("%s: query answer must have exactly one member: %v", where, answer)
	}
	switch {
	case object["refused"] != nil:
		if object["refused"] != true {
			t.Fatalf("%s: refused must be true", where)
		}
	case object["count"] != nil:
		number, ok := object["count"].(json.Number)
		count, err := strconv.Atoi(string(number))
		if !ok || err != nil || test.Generate == nil || count < 0 || count > test.Generate.Count {
			t.Fatalf("%s: count %v needs a generated store of at least that size", where, object["count"])
		}
	case object["records"] != nil:
		ids, ok := object["records"].([]any)
		if !ok || test.Seed == nil {
			t.Fatalf("%s: records need a seeded store", where)
		}
		seen := map[string]bool{}
		for _, value := range ids {
			id, ok := value.(string)
			if !ok || seen[id] || !slices.Contains(test.Seed, id) {
				t.Fatalf("%s: record %v is repeated or not seeded", where, value)
			}
			seen[id] = true
		}
	default:
		t.Fatalf("%s: unknown query answer %v", where, object)
	}
}

func checkCaseInput(t *testing.T, where string, test differential.Case, records map[string]differential.Record) {
	t.Helper()
	switch test.Kind {
	case differential.KindAdmission:
		if len(test.Outputs) == 0 || test.Script != nil || test.Seed != nil || test.Generate != nil || test.Query != nil {
			t.Fatalf("%s: admission takes only outputs", where)
		}
	case differential.KindQuery:
		if test.Query == nil || test.Outputs != nil || test.Script != nil || (test.Seed == nil) == (test.Generate == nil) {
			t.Fatalf("%s: query takes a query and exactly one of seed or generate", where)
		}
		for _, id := range test.Seed {
			if _, exists := records[id]; !exists {
				t.Fatalf("%s: seed names unknown record %q", where, id)
			}
		}
		if test.Generate != nil {
			if _, exists := records[test.Generate.From]; !exists || test.Generate.Count < 1 {
				t.Fatalf("%s: generate %+v", where, *test.Generate)
			}
		}
	case differential.KindCompat:
		if test.Script == nil || test.Outputs != nil || test.Seed != nil || test.Generate != nil || test.Query != nil {
			t.Fatalf("%s: compat takes only a script", where)
		}
	default:
		t.Fatalf("%s: unknown kind %q", where, test.Kind)
	}
	if test.Unrunnable != nil && (test.Unrunnable.Reason == "" || test.Unrunnable.Where == "") {
		t.Fatalf("%s: unrunnable needs a reason and a location", where)
	}
}

func TestDifferentialVectorsAreConsistent(t *testing.T) {
	files, err := differential.Load("testdata/differential")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	if !slices.Equal(names, []string{"listing", "offer", "vault"}) {
		t.Fatalf("vector files %v", names)
	}
	bounds := intendedBoundNames(t)
	for _, name := range names {
		file := files[name]
		if file.Schema != 1 || file.Pair != name || len(file.AdmissionFields) == 0 {
			t.Fatalf("%s: schema %d pair %q fields %v", name, file.Schema, file.Pair, file.AdmissionFields)
		}
		records := file.RecordByID()
		if len(records) != len(file.Records) {
			t.Fatalf("%s: record ids are not unique", name)
		}
		for _, record := range file.Records {
			if !vectorTxidRE.MatchString(record.Txid) || int(record.Vout) >= len(record.Outputs) {
				t.Fatalf("%s: record %s txid %q vout %d of %d", name, record.ID, record.Txid, record.Vout, len(record.Outputs))
			}
		}
		ids := map[string]bool{}
		for _, test := range file.Cases {
			where := name + "/" + test.ID
			if test.Unrunnable != nil {
				t.Fatalf("%s: unrunnable differential cases are forbidden", where)
			}
			if test.ID == "" || ids[test.ID] {
				t.Fatalf("%s: case id is empty or repeated", where)
			}
			ids[test.ID] = true
			checkCaseInput(t, where, test, records)
			equal := differential.Equal(test.Compiled, test.Declared)
			switch {
			case test.Bound == "" && !equal:
				t.Fatalf("%s: answers differ without a bound", where)
			case test.Bound != "" && equal:
				t.Fatalf("%s: bound %q but the answers agree", where, test.Bound)
			case test.Bound != "" && !bounds[test.Bound]:
				t.Fatalf("%s: bound %q is not an intended bound", where, test.Bound)
			}
			for column, raw := range map[string]json.RawMessage{"compiled": test.Compiled, "declared": test.Declared} {
				label := where + " " + column
				answer := decodeAnswer(t, label, raw)
				switch test.Kind {
				case differential.KindAdmission:
					checkAdmissionAnswer(t, label, answer, len(test.Outputs), file.AdmissionFields)
				case differential.KindQuery:
					checkQueryAnswer(t, label, answer, test)
				case differential.KindCompat:
					if _, isText := answer.(string); !isText && answer != nil {
						t.Fatalf("%s: compat answer must be text or null", label)
					}
				}
			}
		}
	}
}
