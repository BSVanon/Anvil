package doctor

import (
	"strings"
	"testing"
)

// The reader takes exactly one version 1 object: nothing after it, no key
// named twice (in any letter case), no row ID twice.
func TestReadRootObservationRefusesTrailingDataAndDuplicates(t *testing.T) {
	good := encodedRootObservation(t, rootObservationNow, []Result{
		{ID: "process.orphan", Status: StatusOK},
		{ID: "systemd.service_active", Status: StatusOK, Fields: map[string]any{"unit": "anvil-a.service"}},
	})
	body := strings.TrimSuffix(string(good), "}")
	cases := map[string]string{
		"extra brace":         string(good) + "}",
		"extra bracket":       string(good) + "]",
		"second object":       string(good) + "{}",
		"duplicate key":       body + `,"version":1}`,
		"duplicate row key":   strings.Replace(string(good), `"status":"ok"`, `"status":"fail","status":"ok"`, 1),
		"duplicate row ID":    strings.Replace(string(good), `"results":[`, `"results":[{"id":"process.orphan","status":"fail"},`, 1),
		"duplicate field key": strings.Replace(string(good), `"unit":"anvil-a.service"`, `"unit":"x","unit":"anvil-a.service"`, 1),
		// encoding/json matches a field name without regard to case, so these
		// would each settle on the last value if the check were exact.
		"case-folded key":     body + `,"Version":1}`,
		"case-folded row key": strings.Replace(string(good), `"status":"ok"`, `"status":"fail","Status":"ok"`, 1),
		"case-folded row ID":  strings.Replace(string(good), `"id":"process.orphan"`, `"id":"x","ID":"process.orphan"`, 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if raw == string(good) {
				t.Fatal("the case did not change the file")
			}
			scope, dir := rootObservationScope(t)
			path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
			writeRootObservationFile(t, scope, path, []byte(raw))
			assertRootObservationUntrusted(t, name, scope, path)
		})
	}
	t.Run("trailing white space is fine", func(t *testing.T) {
		scope, dir := rootObservationScope(t)
		path := RootObservationPath(dir, "/etc/anvil/node-a.toml")
		writeRootObservationFile(t, scope, path, append(append([]byte(nil), good...), " \n"...))
		if observed, rows := ReadRootObservation(scope, path, rootObservationNow, nil); len(observed) != 2 || rows[0].Status != StatusOK {
			t.Fatalf("observed=%v rows=%v", observed, rows)
		}
	})
}
