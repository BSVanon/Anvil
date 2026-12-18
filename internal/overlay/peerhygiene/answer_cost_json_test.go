package peerhygiene

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

func cyclingBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func jsonNumberArray(b []byte) string {
	raw := make([]byte, 0, len(b)*4+2)
	raw = append(raw, '[')
	for i, v := range b {
		if i > 0 {
			raw = append(raw, ',')
		}
		raw = strconv.AppendUint(raw, uint64(v), 10)
	}
	return string(append(raw, ']'))
}

func checkLookupJSONHeap(t *testing.T, body []byte, wantTypeErr bool) uint64 {
	t.Helper()
	cost := jsonCost(body)
	var err error
	peak, kept := liveHeap(func() any {
		answer := &lookup.LookupAnswer{}
		err = json.Unmarshal(body, answer)
		return answer
	})
	t.Logf("%7d bytes, cost %10d, peak %9d, kept %9d", len(body), cost, peak, kept)
	var typeErr *json.UnmarshalTypeError
	if wantTypeErr && !errors.As(err, &typeErr) || !wantTypeErr && err != nil {
		t.Fatalf("Unmarshal error = %v, want type error = %t", err, wantTypeErr)
	}
	if peak > cost+floatingGarbage || kept > cost {
		t.Errorf("peak %d or kept %d is over jsonCost %d", peak, kept, cost)
	}
	return cost
}

func TestLookupJSONNumberArrayBEEF(t *testing.T) {
	const contentType = "application/json"
	const head = `{"type":"output-list","outputs":[`
	// These payload sizes use the same widths for the script's length and
	// pushdata prefix. Measure the fixed BEEF overhead with a sample.
	const sampleSize = 1024
	overhead := len(txBEEF(t, largeOutputTx(t, sampleSize))) - sampleSize
	buildOutput := func(size int) ([]byte, string) {
		payloadSize := size - overhead
		tx := largeOutputTx(t, payloadSize)
		lock := *tx.Outputs[0].LockingScript
		copy(lock[len(lock)-payloadSize:], cyclingBytes(payloadSize))
		beef := txBEEF(t, tx)
		if len(beef) != size {
			t.Fatalf("synthesized BEEF is %d bytes, want %d", len(beef), size)
		}
		return beef, `{"beef":` + jsonNumberArray(beef) + `,"outputIndex":0}`
	}

	var items []string
	var expected [][]byte
	for _, size := range []int{5504, 8957, 9038, 8946, 1698} {
		beef, item := buildOutput(size)
		items = append(items, item)
		expected = append(expected, beef)
	}
	body := []byte(head + strings.Join(items, ",") + "]}")
	if oldJSONCost(body) <= MaxJSONDecodeCost {
		t.Fatal("five-output fixture must exceed the old JSON decode budget")
	}
	if _, _, err := PrepareLookupAnswer(contentType, body); err != nil {
		t.Fatalf("PrepareLookupAnswer: %v", err)
	}
	answer, err := decodeLookupAnswer(contentType, body)
	if err != nil {
		t.Fatalf("decodeLookupAnswer: %v", err)
	}
	if len(answer.Outputs) != len(expected) {
		t.Fatalf("decoded %d outputs, want %d", len(answer.Outputs), len(expected))
	}
	for i, out := range answer.Outputs {
		if out == nil || !bytes.Equal(out.Beef, expected[i]) || out.OutputIndex != 0 {
			t.Errorf("output %d: BEEF or output index changed", i)
		}
	}
	t.Logf("five outputs with %d decoded BEEF bytes, old cost %d", 5504+8957+9038+8946+1698, oldJSONCost(body))
	const candidateCost = 283_578 // c2d0dce8
	cost := checkLookupJSONHeap(t, body, false)
	// The only numbers outside the byte arrays are five bare zero indices.
	if cost != candidateCost || cost >= MaxJSONDecodeCost/4 {
		t.Fatalf("five-output cost %d, want %d and below a quarter of the decode cap", cost, candidateCost)
	}

	const beefSize = 9 << 10
	_, item := buildOutput(beefSize)
	var largest []byte
	for n := 1; n <= MaxLookupOutputs; n++ {
		raw := []byte(head + item + strings.Repeat(","+item, n-1) + "]}")
		if _, _, err := PrepareLookupAnswer(contentType, raw); err != nil {
			if n == 1 || jsonCost(raw) <= MaxJSONDecodeCost || int64(len(raw)) > MaxLookupResponseBytes {
				t.Fatalf("%d outputs of %d BEEF bytes: %v", n, beefSize, err)
			}
			cost := checkLookupJSONHeap(t, largest, false)
			t.Logf("largest passing answer: %d outputs of %d BEEF bytes, %d body bytes, %.3f cost per body byte; %d outputs rejected: %v",
				n-1, beefSize, len(largest), float64(cost)/float64(len(largest)), n, err)
			return
		}
		largest = raw
	}
	t.Fatal("expected the JSON decode budget to refuse an answer before the output cap")
}

func TestJSONCost_BoundsNumberLiterals(t *testing.T) {
	// Populate encoding/json's field cache before measuring per-answer heap.
	var sample lookup.LookupAnswer
	if err := json.Unmarshal([]byte(`{"result":0,"outputs":[{"outputIndex":0,"beef":[0]}]}`), &sample); err != nil {
		t.Fatal(err)
	}

	longNumber := strings.Repeat("9", 128<<10)
	shortNumber := strings.Repeat("9", 1000)
	manyNumbers := shortNumber + strings.Repeat(","+shortNumber, 99)
	exponent := "-0." + strings.Repeat("0", 128<<10) + "1e-99999"
	for _, shape := range []struct {
		name        string
		body        string
		wantTypeErr bool
	}{
		{"result", `{"result":` + longNumber + `}`, true},
		{"output-index", `{"outputs":[{"outputIndex":` + longNumber + `}]}`, true},
		{"beef-array-fallback", `{"outputs":[{"beef":[` + longNumber + `]}]}`, true},
		{"result-array", `{"result":[` + manyNumbers + `]}`, true},
		{"negative-exponent", `{"result":` + exponent + `}`, false},
	} {
		t.Run(shape.name, func(t *testing.T) {
			body := []byte(shape.body)
			checkLookupJSONHeap(t, body, shape.wantTypeErr)
			// The input is already allocated when liveHeap takes its baseline.
			runtime.KeepAlive(body)
		})
	}
}

func lookupJSONDecodeAlloc(body []byte) (uint64, error) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	answer := &lookup.LookupAnswer{}
	err := json.Unmarshal(body, answer)
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(answer)
	return after.TotalAlloc - before.TotalAlloc, err
}

func TestJSONCost_BoundsDecodeAllocations(t *testing.T) {
	// Warm the field cache before measuring. Include the whole decode in
	// the allocation delta, including its fixed costs.
	var sample lookup.LookupAnswer
	if err := json.Unmarshal([]byte(`{"result":[0,"x"],"outputs":[{"outputIndex":0}]}`), &sample); err != nil {
		t.Fatal(err)
	}

	const size = 512 << 10
	badUTF8 := cyclingBytes(size)
	for i := range badUTF8 {
		badUTF8[i] |= 0x80
	}
	// 1.8 MB exceeded the budget at the measured allocation rate. Keep
	// the larger fixtures just inside the budget with the new charge.
	longNumber := strings.Repeat("9", 340<<10)
	shortNumber := strings.Repeat("9", 128<<10)
	thousandDigits := strings.Repeat("9", 1000)
	result := func(value string) string { return `{"result":` + value + `}` }
	outputIndex := func(value string) string { return `{"outputs":[{"outputIndex":` + value + `}]}` }
	resultString := func(value string) string { return result(`"` + value + `"`) }
	for _, shape := range []struct {
		name        string
		body        string
		wantTypeErr bool
	}{
		{"long-result-number", result(longNumber), true},
		{"short-result-number", result(shortNumber), true},
		{"long-output-index", outputIndex(longNumber), true},
		{"short-output-index", outputIndex(shortNumber), true},
		{"result-number-array", result("[" + thousandDigits + strings.Repeat(","+thousandDigits, 99) + "]"), true},
		{"malformed-utf8", resultString(string(badUTF8)), false},
		{"three-byte-utf8", resultString(strings.Repeat("€", size/3)), false},
		{"unicode-escapes", resultString(strings.Repeat(`\u00e9`, size/6)), false},
		{"newline-escapes", resultString(strings.Repeat(`\n`, size/2)), false},
		{"mixed-escapes-and-malformed-utf8", resultString(strings.Repeat(`\n`+string(badUTF8[:2]), size/4)), false},
	} {
		t.Run(shape.name, func(t *testing.T) {
			body := []byte(shape.body)
			cost := jsonCost(body)
			if shape.wantTypeErr && cost > MaxJSONDecodeCost {
				t.Errorf("number fixture cost %d exceeds the decode cap %d", cost, MaxJSONDecodeCost)
			}
			total, err := lookupJSONDecodeAlloc(body)
			t.Logf("%7d bytes, cost %10d, TotalAlloc %9d", len(body), cost, total)
			var typeErr *json.UnmarshalTypeError
			if shape.wantTypeErr && !errors.As(err, &typeErr) || !shape.wantTypeErr && err != nil {
				t.Fatalf("Unmarshal error type = %T, want type error = %t", err, shape.wantTypeErr)
			}
			if total > cost {
				t.Errorf("decode allocated %d bytes, over jsonCost %d", total, cost)
			}
		})
	}
}

func TestJSONCost_StillRefusesArraysOutsideNumberArrayBEEF(t *testing.T) {
	zeros := "[" + strings.Repeat("0,", 1<<18) + "0]"
	for _, shape := range []struct {
		name string
		body string
	}{
		{"result", `{"result":` + zeros + `}`},
		{"outputs-in-result", `{"result":{"outputs":[{"beef":` + zeros + `}]}}`},
		{"case-folded-outputs", `{"Outputs":[{"beef":` + zeros + `}]}`},
		{"escaped-outputs", `{"outp\u0075ts":[{"beef":` + zeros + `}]}`},
		{"nested-outputs-element", `{"outputs":[[{"beef":` + zeros + `}]]}`},
		{"nested-output-field", `{"outputs":[{"data":{"beef":` + zeros + `}}]}`},
		{"string-value", `{"outputs":[{"tag":"beef","data":` + zeros + `}]}`},
		{"after-outputs", `{"outputs":[{"beef":""}],"data":[{"beef":` + zeros + `}]}`},
		{"mixed-null", `{"outputs":[{"beef":[null,` + zeros[1:] + `}]}`},
		{"mixed-boolean", `{"outputs":[{"beef":[true,` + zeros[1:] + `}]}`},
		{"mixed-object", `{"outputs":[{"beef":[{},` + zeros[1:] + `}]}`},
		{"non-byte-number", `{"outputs":[{"beef":[256,-1,0.5,1e2,` + zeros[1:] + `}]}`},
	} {
		t.Run(shape.name, func(t *testing.T) {
			body := []byte(shape.body)
			if !json.Valid(body) {
				t.Fatal("invalid JSON fixture")
			}
			old := oldJSONCost(body)
			cost := jsonCost(body)
			if cost < old || cost <= MaxJSONDecodeCost {
				t.Fatalf("new cost %d, want at least %d and over cap %d", cost, old, MaxJSONDecodeCost)
			}
			want := fmt.Sprintf("lookup: decoding the JSON answer could cost %d bytes, over the %d-byte cap", cost, MaxJSONDecodeCost)
			if _, _, err := PrepareLookupAnswer("application/json", body); err == nil || err.Error() != want {
				t.Fatalf("PrepareLookupAnswer: %v, want %q", err, want)
			}
		})
	}
}

// oldJSONCost is the original estimator, with the original prices fixed here.
func oldJSONCost(b []byte) uint64 {
	var objects, arrays, seps, strs, strBytes uint64
	inString, escaped := false, false
	for _, c := range b {
		if inString {
			switch {
			case escaped:
				escaped = false
				strBytes++
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			default:
				strBytes++
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			strs++
		case '{':
			objects++
		case '[':
			arrays++
		case ',', ':':
			seps++
		}
	}
	return 4096 + objects*512 + arrays*128 + seps*80 + strs*48 + strBytes + strBytes/8
}
