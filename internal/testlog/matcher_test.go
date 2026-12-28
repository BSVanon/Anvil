package testlog

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTestlogMatcherForms(t *testing.T) {
	// Both byte orders have base64 characters that differ between alphabets.
	raw := append([]byte{0xfb, 0xff}, make([]byte, 28)...)
	raw = append(raw, 0xff, 0xfb)
	s := Sentinels{TxID: hex.EncodeToString(raw)}
	txids := []struct{ name, value string }{
		{"lowercase hex", s.TxID}, {"uppercase hex", strings.ToUpper(s.TxID)},
	}
	encodings := []struct {
		name string
		enc  *base64.Encoding
	}{
		{"standard", base64.StdEncoding}, {"URL", base64.URLEncoding},
		{"unpadded standard", base64.RawStdEncoding}, {"unpadded URL", base64.RawURLEncoding},
	}
	for _, order := range []string{"display", "wire"} {
		for _, encoding := range encodings {
			txids = append(txids, struct{ name, value string }{
				order + " " + encoding.name, encoding.enc.EncodeToString(raw),
			})
		}
		slices.Reverse(raw)
	}
	for _, txid := range txids {
		t.Run(txid.name, func(t *testing.T) {
			for _, form := range []struct{ suffix, kind string }{
				{"", "txid"}, {".0", "dot outpoint"}, {":0", "colon outpoint"}, {"_0", "underscore outpoint"},
			} {
				t.Run(form.kind, func(t *testing.T) {
					value := txid.value + form.suffix
					for _, sample := range []struct{ name, input string }{
						{"literal", value}, {"unicode", unicodeEscapes(value)}, {"mixed", unicodeEscapes(value[:2]) + value[2:]},
					} {
						t.Run(sample.name, func(t *testing.T) {
							// Two occurrences exercise even the previously supported literals.
							want := []Finding{{"log", form.kind}, {"log", form.kind}}
							if got := s.Find("log", sample.input+" "+sample.input); !slices.Equal(got, want) {
								t.Errorf("Find(%q) = %v, want %v", sample.input, got, want)
							}
						})
					}
				})
			}
		})
	}
}

func unicodeEscapes(value string) string {
	var result strings.Builder
	for _, c := range value {
		fmt.Fprintf(&result, `\u%04x`, c)
	}
	return result.String()
}

func TestTestlogMatcherTextForms(t *testing.T) {
	s := For("text forms")
	for _, row := range []struct{ kind, value string }{
		{"path", s.Path}, {"query", s.Query}, {"form", s.Form}, {"referer", s.Referer},
		{"body", s.Body}, {"address", s.Address}, {"upstream", s.Upstream}, {"panic", s.Panic},
	} {
		t.Run(row.kind, func(t *testing.T) {
			for _, input := range []string{unicodeEscapes(row.value), hex.EncodeToString([]byte(row.value)),
				base64.RawStdEncoding.EncodeToString([]byte(row.value))} {
				if got := s.Find("log", input); !slices.Equal(got, []Finding{{"log", row.kind}}) {
					t.Errorf("Find(%q) = %v, want %s", input, got, row.kind)
				}
			}
		})
	}
}

func TestTestlogOutpointBoundary(t *testing.T) {
	s := For("outpoint boundary")
	for _, row := range []struct{ suffix, kind string }{
		{".9", "dot outpoint"}, {".01", "txid"},
	} {
		t.Run(row.suffix, func(t *testing.T) {
			if got := s.Find("log", s.TxID+row.suffix); !slices.Equal(got, []Finding{{"log", row.kind}}) {
				t.Errorf("Find(%s) = %v, want %s", row.suffix, got, row.kind)
			}
		})
	}
}

func TestTestlogDecodedBodyLabels(t *testing.T) {
	for _, surface := range []string{"inner body", "outer body"} {
		t.Run(surface, func(t *testing.T) {
			s := Sentinels{Path: "trace/item"}
			if got := s.Find(surface, `{"debug":"trace\/item"}`); !slices.Equal(got, []Finding{{surface, "path"}}) {
				t.Errorf("Find(%q) = %v, want one path occurrence", surface, got)
			}
		})
	}
}
