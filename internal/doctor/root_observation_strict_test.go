package doctor

import (
	"strings"
	"testing"
)

// The reader takes exactly one version 1 object: nothing after it, no key
// named twice, no row ID twice.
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
