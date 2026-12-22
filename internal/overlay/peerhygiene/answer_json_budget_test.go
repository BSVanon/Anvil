package peerhygiene

import (
	"encoding/base64"
	"fmt"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// budgetCase is a JSON answer the decoder must hold to MaxJSONDecodeCost.
type budgetCase struct {
	name    string
	body    string
	refused bool // the cap refuses it
	badType bool // it holds a number no float64 can hold, which is refused
}

// r2Cases are the shapes the v3.9.12 review found that encoding/json
// allocated well past what the estimate that preceded this decoder charged for
// them, each at a size the cap admits and one it refuses.
func r2Cases() []budgetCase {
	// backslash-u, written so the source holds no escape of its own.
	u := func(hex string) string { return "\x5cu" + hex }
	result := func(v string) string { return `{"type":"freeform","result":` + v + `}` }
	var cases []budgetCase
	add := func(name, body string, refused bool) {
		cases = append(cases, budgetCase{name: name, body: body, refused: refused})
	}

	// Unpaired surrogate escapes: six bytes in, three out, and encoding/json
	// allocated four times the old charge for them. The decoder sizes each
	// string by its text, so every one of these fits the body cap.
	for _, n := range []int{100_000, 250_000, int(MaxLookupResponseBytes-200) / 6} {
		add(fmt.Sprintf("unpaired surrogates in a string x%d", n), result(`"`+strings.Repeat(u("D800"), n)+`"`), false)
		add(fmt.Sprintf("unpaired surrogates in a key x%d", n), result(`{"`+strings.Repeat(u("D800"), n)+`":0}`), false)
	}
	// Long escaped or unknown keys, and a key that no field reads.
	for _, n := range []int{20_000, 200_000, 330_000} {
		add(fmt.Sprintf("escaped result key x%d", n), result(`{"`+strings.Repeat(u("0061"), n)+`":0}`), false)
		add(fmt.Sprintf("long unknown result key x%d", n), result(`{"`+strings.Repeat("k", 6*n)+`":0}`), 6*n > 1_700_000)
	}
	huge := strings.Repeat(u("0061"), 330_000)
	add("escaped unknown answer key", `{"`+huge+`":[1,2],"type":"t"}`, false)
	add("escaped output-field key", `{"outputs":[{"`+huge+`":1,"outputIndex":2}]}`, false)
	// Arrays of bare zeros and nulls.
	for _, n := range []int{5_000, 12_000, 100_000, 500_000} {
		add(fmt.Sprintf("bare zeros x%d", n), result("["+strings.Repeat("0,", n-1)+"0]"), n > 12_000)
		add(fmt.Sprintf("nulls x%d", n), result("["+strings.Repeat("null,", n-1)+"null]"), n > 12_000)
	}
	// Plain strings around the allocator's size-class boundaries.
	for _, n := range []int{1<<20 - 3, 1 << 20, 1<<20 + 1, 1<<20 + 1<<19, 1<<20 + 1<<19 + 1<<18, 1<<21 - 200} {
		add(fmt.Sprintf("plain string of %d bytes", n), result(`"`+strings.Repeat("a", n)+`"`), n > 1<<20+1<<19+1<<18)
	}
	// The costliest honest-looking shapes.
	add("tiny objects", result("["+strings.Repeat(`{"":0},`, 299_000)+`{"":0}]`), true)
	add("empty arrays", result("["+strings.Repeat(`[],`, 600_000)+`[]]`), true)
	// Null output slots are pointers in the slice, so they are charged too.
	add("null outputs beside a long string",
		`{"outputs":[`+strings.Repeat("null,", MaxLookupOutputs-1)+`null],"result":"`+strings.Repeat("a", 1_800_000)+`"}`, true)
	// The costly shapes of the estimate's own tests: each at a size the cap
	// admits and one it refuses.
	const size = 512 << 10
	repeated := func(elem string, n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat(elem+",", n), ",") + "]"
	}
	var keys strings.Builder
	keys.WriteString("{")
	for i := 0; i < size/9; i++ {
		fmt.Fprintf(&keys, `"%x":0,`, i)
	}
	longMap := strings.TrimSuffix(keys.String(), ",") + "}"
	for _, shape := range []struct {
		name, elem string
		ok, big    int
	}{
		{"empty objects", `{}`, 2_000, size / 3},
		{"empty strings", `""`, 5_000, size / 3},
		{"nesting", `[[[[0]]]]`, 1_000, size / 10},
	} {
		add(shape.name+" admitted", result(repeated(shape.elem, shape.ok)), false)
		add(shape.name+" refused", result(repeated(shape.elem, shape.big)), true)
	}
	add("one long map admitted", result(longMap[:strings.Index(longMap[3000:], ",")+3000]+"}"), false)
	add("one long map refused", result(longMap), true)
	add("empty outputs admitted", `{"type":"output-list","outputs":`+repeated("{}", MaxLookupOutputs)+`}`, false)
	add("empty outputs refused", `{"type":"output-list","outputs":`+repeated("{}", size/3)+`}`, true)
	// Numbers float64 cannot hold: strconv copies the literal into its error.
	cases = append(cases,
		budgetCase{name: "long number", body: result(strings.Repeat("9", 1_500_000)), badType: true},
		budgetCase{name: "long number inside an array", body: result("[" + strings.Repeat("9", 1_000_000) + "]"), badType: true})
	return cases
}

// isCapRefusal reports whether err is a refusal for passing the decode budget
// or the output count.
func isCapRefusal(err error) bool {
	return isBudgetRefusal(err) || err != nil && strings.HasPrefix(err.Error(), "lookup: the answer lists ")
}

func isBudgetRefusal(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "lookup: decoding the JSON answer could cost ") &&
		strings.HasSuffix(err.Error(), fmt.Sprintf(" bytes, over the %d-byte cap", MaxJSONDecodeCost))
}

// totalAlloc is the bytes f allocates in all, garbage included.
func totalAlloc(f func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestDecodeJSONAnswer_HoldsTheCapOnTheReviewedShapes measures the heap of the
// decoder, and of go-sdk's decoder reading what is handed on, in a quiet
// process: the tests of this package run one at a time and the decoders run
// on the test's own goroutine. At each shape it checks that the decoder's peak
// heap and everything it allocates in all, garbage included, stay within
// MaxJSONDecodeCost, so a refusal comes before the allocation it prevents, and
// that go-sdk's decode of the body handed on allocates no more in all.
func TestDecodeJSONAnswer_HoldsTheCapOnTheReviewedShapes(t *testing.T) {
	// Fill encoding/json's field cache before measuring.
	warm := []byte(`{"type":"t","result":[0,"x"],"outputs":[{"beef":"AA==","outputIndex":0}]}`)
	if _, err := stdAnswer(warm); err != nil {
		t.Fatal(err)
	}
	for _, c := range r2Cases() {
		t.Run(c.name, func(t *testing.T) {
			body := []byte(c.body)
			var answer *lookup.LookupAnswer
			var err error
			peak, _ := liveHeap(func() any {
				answer, err = decodeJSONAnswer(body)
				return answer
			})
			total := totalAlloc(func() { _, _ = decodeJSONAnswer(body) })
			t.Logf("%8d bytes: peak %8d, allocated in all %8d of %d, refused %t", len(body), peak, total, MaxJSONDecodeCost, err != nil)
			if c.badType != (err == errJSONType) || !c.badType && (c.refused != isCapRefusal(err) || !c.refused && err != nil) {
				t.Fatalf("decodeJSONAnswer: %v, want refused = %t, bad type = %t", err, c.refused, c.badType)
			}
			if peak > MaxJSONDecodeCost+floatingGarbage || total > MaxJSONDecodeCost {
				t.Errorf("peak %d or total allocated %d is over the %d-byte cap", peak, total, MaxJSONDecodeCost)
			}
			if c.refused || c.badType {
				return
			}
			handed := encodeJSONAnswer(answer)
			if upstream := totalAlloc(func() { _, _ = stdAnswer(handed) }); upstream > MaxJSONDecodeCost {
				t.Errorf("go-sdk's decode of the %d-byte body handed on allocates %d bytes in all, past the %d-byte cap", len(handed), upstream, MaxJSONDecodeCost)
			} else {
				t.Logf("handed on %8d bytes: go-sdk's decode allocates %8d in all", len(handed), upstream)
			}
		})
	}
}

// The compatibility edge of the estimate that preceded this decoder: more than
// 717 outputs with a non-zero outputIndex, or about 354 whose base64 holds
// only escaped slashes, passed 2 MiB of price.
func TestDecodeJSONAnswer_AdmitsTheCompatibilityEdge(t *testing.T) {
	t.Run("outputs at a non-zero index", func(t *testing.T) {
		beef := base64.StdEncoding.EncodeToString(cyclingBytes(64))
		for _, n := range []int{717, 718, 1000, MaxLookupOutputs} {
			item := `{"beef":"` + beef + `","outputIndex":7}`
			body := []byte(`{"type":"output-list","outputs":[` + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + `]}`)
			answer, err := decodeLookupAnswer("application/json", body)
			if err != nil || len(answer.Outputs) != n || answer.Outputs[n-1].OutputIndex != 7 {
				t.Fatalf("%d outputs: %v", n, err)
			}
			peak, kept := liveHeap(func() any { a, _ := decodeJSONAnswer(body); return a })
			total := totalAlloc(func() { _, _ = decodeJSONAnswer(body) })
			t.Logf("%5d outputs, %7d bytes: peak %8d, kept %8d, allocated in all %8d", n, len(body), peak, kept, total)
			if peak > MaxJSONDecodeCost+floatingGarbage || kept > MaxJSONDecodeCost || total > MaxJSONDecodeCost {
				t.Errorf("%d outputs: peak %d, kept %d or total allocated %d is over the cap", n, peak, kept, total)
			}
		}
		if _, err := decodeLookupAnswer("application/json", []byte(`{"outputs":[`+strings.Repeat(`{},`, MaxLookupOutputs)+`{}]}`)); err == nil ||
			err.Error() != fmt.Sprintf("lookup: the answer lists %d outputs, over the %d-output cap", MaxLookupOutputs+1, MaxLookupOutputs) {
			t.Fatalf("one output past the cap: %v", err)
		}
	})
	t.Run("outputs whose slashes are all escaped", func(t *testing.T) {
		raw := make([]byte, 1500)
		for i := range raw {
			raw[i] = 0xff // base64 of 0xff bytes is slashes alone
		}
		text := base64.StdEncoding.EncodeToString(raw)
		escaped := strings.ReplaceAll(text, "/", `\/`)
		if strings.Trim(text, "/") != "" {
			t.Fatal("fixture is not all slashes")
		}
		for _, n := range []int{353, 354, 400} {
			item := `{"beef":"` + escaped + `","outputIndex":1}`
			body := []byte(`{"type":"output-list","outputs":[` + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + `]}`)
			if int64(len(body)) > MaxLookupResponseBytes {
				t.Fatalf("fixture of %d bytes is past the body cap", len(body))
			}
			answer, err := decodeLookupAnswer("application/json", body)
			if err != nil || len(answer.Outputs) != n || len(answer.Outputs[0].Beef) != len(raw) {
				t.Fatalf("%d escaped outputs: %v", n, err)
			}
			peak, kept := liveHeap(func() any { a, _ := decodeJSONAnswer(body); return a })
			total := totalAlloc(func() { _, _ = decodeJSONAnswer(body) })
			t.Logf("%5d outputs, %7d bytes: peak %8d, kept %8d, allocated in all %8d", n, len(body), peak, kept, total)
			if peak > MaxJSONDecodeCost+floatingGarbage || kept > MaxJSONDecodeCost || total > MaxJSONDecodeCost {
				t.Errorf("%d escaped outputs: peak %d, kept %d or total allocated %d is over the cap", n, peak, kept, total)
			}
		}
	})
}

// BEEF given as number arrays stays within the cap and decodes to the bytes
// the numbers name, whatever else the answer holds.
func TestDecodeJSONAnswer_NumberArrayBEEF(t *testing.T) {
	beef := cyclingBytes(9 << 10)
	item := `{"beef":` + jsonNumberArray(beef) + `,"outputIndex":0}`
	var passed int
	for n := 1; n <= 80; n++ {
		body := []byte(`{"type":"output-list","outputs":[` + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + `]}`)
		if int64(len(body)) > MaxLookupResponseBytes {
			break
		}
		answer, err := decodeJSONAnswer(body)
		if err != nil {
			if !isBudgetRefusal(err) && !strings.Contains(err.Error(), "BEEF exceeds capacity") {
				t.Fatalf("%d outputs: %v", n, err)
			}
			break
		}
		for _, out := range answer.Outputs {
			if string(out.Beef) != string(beef) {
				t.Fatalf("%d outputs: BEEF bytes changed", n)
			}
		}
		passed = n
	}
	if passed < 40 {
		t.Fatalf("only %d outputs of 9 KiB passed", passed)
	}
	t.Logf("%d outputs of 9 KiB as number arrays pass", passed)
}

func TestDecodeJSONAnswer_RefusesNestingAndSizeWithFixedMessages(t *testing.T) {
	deep := `{"result":` + strings.Repeat("[", maxJSONDepth+1) + strings.Repeat("]", maxJSONDepth+1) + `}`
	if _, err := decodeJSONAnswer([]byte(deep)); err != errJSONDepth {
		t.Fatalf("nesting one level past the cap: %v", err)
	}
	ok := `{"result":` + strings.Repeat("[", maxJSONDepth-1) + strings.Repeat("]", maxJSONDepth-1) + `}`
	if _, err := decodeJSONAnswer([]byte(ok)); err != nil {
		t.Fatalf("nesting within the cap: %v", err)
	}
	for _, body := range []string{`{"result":`, `{"type":7}`, `{"outputs":[{"beef":"%%"}]}`} {
		_, err := decodeJSONAnswer([]byte(body))
		if err == nil || err != errJSONMalformed && err != errJSONType {
			t.Fatalf("%s: %v, want one of the two fixed refusals", body, err)
		}
	}
	// A number the float64 cannot hold is refused without echoing it.
	if _, err := decodeJSONAnswer([]byte(`{"result":` + strconv.Itoa(1) + strings.Repeat("0", 400) + `}`)); err != errJSONType {
		t.Fatalf("number past float64: %v", err)
	}
}
