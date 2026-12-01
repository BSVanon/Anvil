// Package differential loads the golden differential vector files kept in
// ../testdata/differential. Each case carries the answer the compiled service
// gave and the answer a declaration must give; the schema is described in the
// README beside the files. The package only reads and compares vectors: it runs
// neither compiled nor declared code.
package differential

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// Case kinds.
const (
	KindAdmission = "admission"
	KindQuery     = "query"
	KindCompat    = "compat"
)

// LongString is the string length above which projected answers carry a digest.
const LongString = 1024

// File is one vector file for one compiled/declared service pair.
type File struct {
	Schema          int      `json:"schema"`
	Pair            string   `json:"pair"`
	AdmissionFields []string `json:"admission_fields"`
	Records         []Record `json:"records"`
	Cases           []Case   `json:"cases"`
}

// Record is a stored output that query cases seed.
type Record struct {
	ID         string   `json:"id"`
	Txid       string   `json:"txid"`
	Vout       uint32   `json:"vout"`
	AdmittedAt string   `json:"admitted_at"`
	Outputs    []Output `json:"outputs"`
}

// Output is one transaction output.
type Output struct {
	Script   Bytes  `json:"script"`
	Satoshis uint64 `json:"satoshis"`
}

// Generate seeds Count copies of the stored record From under generated
// outpoints whose txids are the 64-digit hex of 1..Count.
type Generate struct {
	From  string `json:"from"`
	Count int    `json:"count"`
}

// Unrunnable marks a case the compiled code cannot be run on.
type Unrunnable struct {
	Reason string `json:"reason"`
	Where  string `json:"where"`
}

// Case is one differential vector.
type Case struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Note       string          `json:"note,omitempty"`
	Outputs    []Output        `json:"outputs,omitempty"`
	Script     *Bytes          `json:"script,omitempty"`
	Seed       []string        `json:"seed,omitempty"`
	Generate   *Generate       `json:"generate,omitempty"`
	Query      *Text           `json:"query,omitempty"`
	Compiled   json.RawMessage `json:"compiled"`
	Declared   json.RawMessage `json:"declared"`
	Bound      string          `json:"bound,omitempty"`
	Unrunnable *Unrunnable     `json:"unrunnable,omitempty"`
}

// AdmissionAnswer builds the answer of an admission case: the admitted output
// positions in order, and the projected admission fields of each, keyed by the
// position in decimal. A case with no admitted output answers {"admitted":[]}.
func AdmissionAnswer(admitted []int, fields map[string]map[string]any) map[string]any {
	answer := map[string]any{"admitted": append([]int{}, admitted...)}
	if len(fields) > 0 {
		answer["fields"] = fields
	}
	return answer
}

// RecordsAnswer builds a query answer that lists record IDs in answer order.
func RecordsAnswer(ids []string) map[string]any {
	return map[string]any{"records": append([]string{}, ids...)}
}

// CountAnswer builds the query answer of a generated seed: the number of
// answered outputs.
func CountAnswer(n int) map[string]any { return map[string]any{"count": n} }

// RefusedAnswer builds the answer of a refused query.
func RefusedAnswer() map[string]any { return map[string]any{"refused": true} }

// Bytes decodes an array of segments: a string is lowercase hex and an object
// {"repeat":hex,"count":n} repeats that hex n times.
type Bytes []byte

// Text decodes a string, or an array of segments: a string is literal text, an
// object {"repeat":text,"count":n} repeats that text n times and an object
// {"hex":h} is the raw bytes h encodes, which need not be valid UTF-8.
type Text []byte

type segment struct {
	Repeat string `json:"repeat"`
	Count  int    `json:"count"`
	Hex    string `json:"hex"`
}

func decodeSegments(data []byte, rawHex bool, decode func(string) ([]byte, error)) ([]byte, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return nil, err
	}
	var out []byte
	for _, part := range parts {
		var text string
		if err := json.Unmarshal(part, &text); err == nil {
			value, err := decode(text)
			if err != nil {
				return nil, err
			}
			out = append(out, value...)
			continue
		}
		var repeated segment
		dec := json.NewDecoder(bytes.NewReader(part))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&repeated); err != nil {
			return nil, fmt.Errorf("invalid segment %s", part)
		}
		if rawHex && repeated.Hex != "" && repeated.Repeat == "" && repeated.Count == 0 {
			value, err := hex.DecodeString(repeated.Hex)
			if err != nil {
				return nil, err
			}
			out = append(out, value...)
			continue
		}
		if repeated.Count < 1 || repeated.Hex != "" {
			return nil, fmt.Errorf("invalid segment %s", part)
		}
		value, err := decode(repeated.Repeat)
		if err != nil {
			return nil, err
		}
		out = append(out, bytes.Repeat(value, repeated.Count)...)
	}
	return out, nil
}

// UnmarshalJSON implements json.Unmarshaler.
func (b *Bytes) UnmarshalJSON(data []byte) error {
	out, err := decodeSegments(data, false, func(text string) ([]byte, error) {
		if text != strings.ToLower(text) {
			return nil, fmt.Errorf("hex %q is not lowercase", text)
		}
		return hex.DecodeString(text)
	})
	*b = out
	return err
}

// UnmarshalJSON implements json.Unmarshaler.
func (t *Text) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*t = []byte(text)
		return nil
	}
	out, err := decodeSegments(data, true, func(text string) ([]byte, error) { return []byte(text), nil })
	*t = out
	return err
}

// Load reads every *.json vector file in dir, keyed by base name.
func Load(dir string) (map[string]*File, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	files := make(map[string]*File, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := validateVectorJSON(data); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		var file File
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&file); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		files[strings.TrimSuffix(filepath.Base(path), ".json")] = &file
	}
	return files, nil
}

// RecordByID indexes the file's records.
func (f *File) RecordByID() map[string]Record {
	records := make(map[string]Record, len(f.Records))
	for _, record := range f.Records {
		records[record.ID] = record
	}
	return records
}

// Project keeps the named members of a JSON object. A string longer than
// LongString bytes becomes {"sha256":hex,"length":n}.
func Project(names []string, object []byte) (map[string]any, error) {
	var all map[string]any
	dec := json.NewDecoder(bytes.NewReader(object))
	dec.UseNumber()
	if err := dec.Decode(&all); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(names))
	for _, name := range names {
		value, exists := all[name]
		if !exists {
			continue
		}
		if text, ok := value.(string); ok && len(text) > LongString {
			sum := sha256.Sum256([]byte(text))
			value = map[string]any{"sha256": hex.EncodeToString(sum[:]), "length": json.Number(fmt.Sprint(len(text)))}
		}
		out[name] = value
	}
	return out, nil
}

// Equal reports whether two JSON texts hold the same value, comparing numbers
// by their spelling.
func Equal(a, b []byte) bool {
	var left, right any
	da := json.NewDecoder(bytes.NewReader(a))
	da.UseNumber()
	db := json.NewDecoder(bytes.NewReader(b))
	db.UseNumber()
	if da.Decode(&left) != nil || db.Decode(&right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

// Marshal encodes an observed answer for comparison and failure messages.
func Marshal(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return []byte(fmt.Sprintf("%q", err.Error()))
	}
	return data
}
