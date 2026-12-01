package declared

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func FuzzParse(f *testing.F) {
	var files []string
	for _, directory := range []string{"valid", "invalid"} {
		matches, _ := filepath.Glob(filepath.Join("testdata", directory, "*.json"))
		files = append(files, matches...)
	}
	for _, file := range files {
		if data, err := os.ReadFile(file); err == nil {
			f.Add(data)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		declaration, err := Parse(data)
		if err != nil {
			return
		}
		if err := validateDeclaration(validationRoot(), declaration); err != nil {
			t.Fatalf("Parse accepted declaration rejected by validator: %v", err)
		}
		encoded, err := json.Marshal(declaration)
		if err != nil {
			t.Fatalf("accepted declaration does not marshal: %v", err)
		}
		reparsed, err := Parse(encoded)
		if err != nil {
			t.Fatalf("accepted declaration does not parse after marshal: %v", err)
		}
		if !reflect.DeepEqual(declaration, reparsed) {
			t.Fatalf("accepted declaration changed after typed round trip")
		}
	})
}
