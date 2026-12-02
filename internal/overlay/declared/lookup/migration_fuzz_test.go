package lookup

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
)

// FuzzMigrationRecordedQueries keeps every former differential fuzz seed as a
// regression input, now checked against the frozen compiled answer column.
func FuzzMigrationRecordedQueries(f *testing.F) {
	files := loadMigrationVectors(f)
	names := []string{"offer", "listing", "vault"}
	for pairIndex, name := range names {
		caseIndex := 0
		for _, test := range files[name].Cases {
			if test.Kind != differential.KindQuery || test.Generate != nil || test.Query == nil || !differential.Equal(test.Compiled, test.Declared) {
				continue
			}
			f.Add(uint8(pairIndex), uint16(caseIndex))
			caseIndex++
		}
	}
	f.Fuzz(func(t *testing.T, pairByte uint8, caseByte uint16) {
		name := names[int(pairByte)%len(names)]
		file := files[name]
		cases := make([]differential.Case, 0)
		for _, test := range file.Cases {
			if test.Kind == differential.KindQuery && test.Generate == nil && test.Query != nil && differential.Equal(test.Compiled, test.Declared) {
				cases = append(cases, test)
			}
		}
		test := cases[int(caseByte)%len(cases)]
		observed := runMigrationQuery(t, migrationPairs[name], file, test)
		assertMigrationAnswer(t, observed, test.Compiled)
	})
}
