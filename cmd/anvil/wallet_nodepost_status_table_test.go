package main

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// statusAnswerCase is one row of the fix 5+6 review's probe table. kind is
// the one status source under test: arc (arc.invalid), bsv (a
// bsv-broadcaster at bsv.invalid) or woc (the tx-info source at
// woc.invalid). fields are the reply's fields after its txid.
type statusAnswerCase struct {
	name, kind, fields string
	// tx404: the tx-info source is configured too and answers 404 (clean);
	// for kind woc, a second ARC endpoint answers SEEN_ON_NETWORK instead.
	tx404 bool
	want  error // nil: clean, goes on to the strict spend checks
}

// statusAnswerCases are the review's cases with the outcomes the rule gives:
// one mined indication in any form, in any answer, refuses as reported
// mined; with no clean txid-bound answer from any source, it refuses as
// status unavailable; only a clean answer goes on.
func statusAnswerCases() []statusAnswerCase {
	mined, none := nodepost.ErrReportedMined, nodepost.ErrStatusUnavailable
	return []statusAnswerCase{
		{"flip-stays", "arc", "", false, mined},
		{"flip-first-only", "arc", "", false, mined},
		{"flip-second-only", "arc", "", false, mined},
		{"flip-outage-plus-404", "arc", "", true, mined},
		{"arc-cooling", "arc", "", false, mined},
		{"bsv-rejected-with-height", "bsv", `"txStatus":"REJECTED","blockHeight":900005`, true, mined},
		{"bsv-rejected-path-only", "bsv", `"txStatus":"REJECTED","merklePath":"ab"`, true, mined},
		{"bsv-immutable", "bsv", `"txStatus":"IMMUTABLE"`, true, mined},
		{"bsv-upper", "bsv", `"txStatus":"Confirmed"`, true, mined},
		{"bsv-lower-immutable", "bsv", `"txStatus":" immutable "`, false, mined},
		{"arc-space-padded", "arc", `"txStatus":"  CoNfIrMeD  "`, false, mined},
		{"arc-tab-mined", "arc", `"txStatus":"\tMINED"`, false, mined},
		{"bsv-newline-confirmed", "bsv", `"txStatus":"CONFIRMED\n"`, false, mined},
		{"arc-long-pad", "arc", `"txStatus":"` + strings.Repeat(" ", 201) + `MINED"`, false, mined},
		{"arc-stale", "arc", `"txStatus":"   mInEd_in_stale_block  "`, false, mined},
		{"arc-mined-upper-code", "arc", `"txStatus":"MINED_IN_STALE_BLOCK"`, false, mined},
		{"arc-confirmations", "arc", `"txStatus":"SEEN_ON_NETWORK","confirmations":8`, false, mined},
		{"bsv-confirmations", "bsv", `"confirmations":8`, true, mined},
		{"arc-malformed-height", "arc", `"txStatus":"MINED","blockHeight":"900005"`, true, mined},
		{"arc-negative-height", "arc", `"txStatus":"MINED","blockHeight":-1`, true, mined},
		{"arc-bad-flag", "arc", `"txStatus":"MINED","blockHeight":900005,"alreadyKnown":1`, true, mined},
		{"bsv-malformed-info", "bsv", `"txStatus":"MINED","extraInfo":{}`, true, mined},
		{"arc-blank-with-height", "arc", `"txStatus":"   ","blockHeight":4`, false, mined},
		{"arc-hash-no-status", "arc", `"blockHash":"ab"`, false, mined},
		{"arc-blockhash", "arc", `"txStatus":"SEEN_ON_NETWORK","blockHash":"ab"`, false, mined},
		{"bsv-path", "bsv", `"merklePath":"ab"`, false, mined},
		{"woc-confirmations", "woc", `"confirmations":8`, false, mined},
		{"woc-malformed-height", "woc", `"blockheight":"900005","confirmations":8`, true, mined},
		{"woc-with-height", "woc", `"blockheight":900005`, false, mined},
		{"woc-path", "woc", `"merklePath":"abc"`, false, mined},
		{"woc-mined", "woc", `"txStatus":"MINED"`, false, mined},
		{"woc-upper", "woc", `"blockHash":"ab"`, false, mined},
		// Added in fix 7 (not in the review's table): whitespace inside the
		// status word, an em space, is removed too.
		{"arc-inner-space", "arc", "\"txStatus\":\"CON FIRMED\"", false, mined},
		// Added in fix 8: the tx-info record the proof lookup saw first
		// reports mined; the status check's own tx-info request (the second)
		// gets a clean record. Only the tx-info observer remembers the first.
		{"woc-flip", "woc", "", false, mined},

		{"arc-space", "arc", `"txStatus":"   "`, false, none},
		{"bsv-space", "bsv", `"txStatus":"   "`, false, none},
		{"arc-empty", "arc", `"txStatus":""`, false, none},
		{"arc-unknown", "arc", `"txStatus":"UNKNOWN"`, false, none},
		{"bsv-unknown", "bsv", `"txStatus":"UNKNOWN"`, false, none},
		{"arc-null", "arc", "", false, none},
		{"arc-nullstatus", "arc", `"txStatus":null`, false, none},
		{"bsv-null", "bsv", "", false, none},
		{"bsv-nullstatus", "bsv", `"txStatus":null`, false, none},
		{"arc-empty-body", "arc", "", false, none},
		{"bsv-empty-body", "bsv", "", false, none},
		{"arc-other", "arc", "", false, none},
		{"bsv-other", "bsv", "", false, none},
		{"arc-id", "arc", "", false, none},
		{"arc-bad-json", "arc", `"txStatus":`, false, none},
		{"arc-200-error", "arc", `"error":"try again"`, false, none},
		{"bsv-404", "bsv", "", false, none},
		{"arc-503-404", "arc", "", false, none},
		{"woc-empty-body", "woc", "", false, none},
		{"woc-null", "woc", "", false, none},
		{"woc-other", "woc", "", false, none},

		{"arc-cooling-clean", "arc", "", false, nil},
		{"woc-id", "woc", "", false, nil},
		{"woc-nullfields", "woc", `"blockheight":null,"blockhash":null,"confirmations":null`, false, nil},
	}
}

// statusAnswerReply is the case's reply on its n-th request (from 1) to the
// source under test. The flip cases answer MINED with a height and a block
// hash on some requests and SEEN_ON_NETWORK on the others: the proof
// lookups and the status check share /v1/tx/{txid}.
func statusAnswerReply(c statusAnswerCase, original string, n int32) (int, string) {
	minedRecord := arcRecord(original, "MINED", `,"blockHeight":900005,"blockHash":"`+strings.Repeat("ab", 32)+`"`)
	switch {
	case c.name == "woc-flip":
		if n == 1 {
			return offlineMinedRecord(original)()
		}
		return http.StatusOK, `{"txid":"` + original + `"}`
	case strings.HasPrefix(c.name, "flip-"):
		if c.name == "flip-outage-plus-404" && n >= 3 {
			return http.StatusServiceUnavailable, ""
		}
		if (c.name == "flip-stays" && n >= 2) || (c.name == "flip-first-only" && n == 1) || (c.name != "flip-first-only" && n == 2) {
			return http.StatusOK, minedRecord
		}
		return http.StatusOK, arcRecord(original, "SEEN_ON_NETWORK", "")
	case strings.HasPrefix(c.name, "arc-cooling"):
		if n == 1 {
			return http.StatusServiceUnavailable, ""
		}
		if c.name == "arc-cooling-clean" {
			return http.StatusOK, arcRecord(original, "SEEN_ON_NETWORK", "")
		}
		return http.StatusOK, arcRecord(original, "MINED", "")
	case c.name == "arc-503-404":
		return http.StatusServiceUnavailable, ""
	case c.name == "bsv-404":
		return http.StatusNotFound, ""
	case strings.HasSuffix(c.name, "-empty-body"):
		return http.StatusOK, ""
	case strings.HasSuffix(c.name, "-null"):
		return http.StatusOK, "null"
	case strings.HasSuffix(c.name, "-other"):
		return http.StatusOK, arcRecord(strings.Repeat("ab", 32), "SEEN_ON_NETWORK", "")
	}
	id := original
	if strings.HasSuffix(c.name, "-upper") {
		id = strings.ToUpper(id)
	}
	body := `{"txid":"` + id + `"`
	if c.fields != "" {
		body += "," + c.fields
	}
	return http.StatusOK, body + "}"
}

// Fix 7 item 4: the review's probe table through the CLI's offline run,
// every request's host asserted. A refusal comes before any strict spend
// check; a clean answer goes on to them and to the release checkpoint.
func TestOfflineOriginalStatusAnswers(t *testing.T) {
	for _, c := range statusAnswerCases() {
		t.Run(c.name, func(t *testing.T) {
			f := newOfflineFixture(t)
			original := f.original.TxID().String()
			f.cfg.Providers.Order = []string{"bananablocks"}
			f.cfg.ARC.Broadcasters = nil
			f.cfg.ARC.Enabled = true
			routes := offlineRoutes{"bb.invalid": {}}
			allowed := []string{"bb.invalid"}
			woc := c.kind == "woc" || c.tx404
			if woc {
				f.cfg.Providers.Order = []string{"whatsonchain", "bananablocks"}
				routes["woc.invalid"] = map[string]func() (int, string){}
				allowed = append(allowed, "woc.invalid")
			}
			if (c.kind == "woc" && c.tx404) || c.name == "arc-503-404" {
				// A second ARC endpoint: SEEN_ON_NETWORK for kind woc, else 404.
				f.cfg.ARC.Broadcasters = append(f.cfg.ARC.Broadcasters, config.BroadcasterConfig{Kind: txrelay.BroadcasterARC, URL: "http://other.invalid"})
				allowed = append(allowed, "other.invalid")
				routes["other.invalid"] = map[string]func() (int, string){}
				if c.kind == "woc" {
					routes["other.invalid"]["/v1/tx/"+original] = offlineReply(http.StatusOK, arcRecord(original, "SEEN_ON_NETWORK", ""))
				}
			}
			host, path, kind := c.kind+".invalid", "/v1/tx/"+original, txrelay.BroadcasterARC
			if c.kind != "arc" {
				path, kind = "/tx/"+original, txrelay.BroadcasterBSVBroadcaster
			}
			if c.kind != "woc" {
				f.cfg.ARC.Broadcasters = append(f.cfg.ARC.Broadcasters, config.BroadcasterConfig{Kind: kind, URL: "http://" + host})
				allowed = append(allowed, host)
				routes[host] = map[string]func() (int, string){}
			}
			if strings.HasPrefix(c.name, "flip-") || strings.HasPrefix(c.name, "arc-cooling") || c.name == "woc-flip" {
				f.originalInFolder(t)
			} else {
				f.cfg.Content.TxFolder = ""
			}
			var requests atomic.Int32
			routes[host][path] = func() (int, string) { return statusAnswerReply(c, original, requests.Add(1)) }
			var spentAsked, infoAsked atomic.Int32
			if c.tx404 && c.kind != "woc" {
				routes["woc.invalid"]["/tx/"+original] = counted(&infoAsked, offlineReply(http.StatusNotFound, ""))
			}
			f.staleUnspent(routes, woc)
			for h, paths := range routes {
				for p, reply := range paths {
					if strings.Contains(p, "/spen") {
						routes[h][p] = counted(&spentAsked, reply)
					}
				}
			}
			f.serve(t, routes)
			a := f.statusAttempt(t)
			f.requireHosts(t, allowed...)
			if c.tx404 && c.kind != "woc" && infoAsked.Load() == 0 {
				t.Fatalf("the tx-info source was never asked about the original")
			}
			if c.name == "woc-flip" && requests.Load() < 2 {
				t.Fatalf("tx-info asked %d times, want the proof lookup's and the status check's", requests.Load())
			}
			t.Logf("RESULT %s requests=%d prepared=%v release=%v spent=%d err=%v", c.name, requests.Load(), a.prepared, a.released, spentAsked.Load(), a.err)
			if c.want == nil {
				if !a.prepared || !a.released || spentAsked.Load() == 0 {
					t.Fatalf("clean: prepared=%v released=%v spent checks=%d err=%v", a.prepared, a.released, spentAsked.Load(), a.err)
				}
				return
			}
			if a.prepared || a.released || !errors.Is(a.err, c.want) || a.err.Error() != c.want.Error() || spentAsked.Load() != 0 || nodepost.RecoveryInterrupted(f.dir) {
				t.Fatalf("prepared=%v released=%v spent checks=%d err=%v, want %v", a.prepared, a.released, spentAsked.Load(), a.err, c.want)
			}
		})
	}
}
