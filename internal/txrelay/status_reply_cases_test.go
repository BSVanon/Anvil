package txrelay

import "strings"

// statusReplyCase is one decision of the offline-recovery status detector.
// kind is arc, bsv (bsv-broadcaster) or info (a tx-info record). code is the
// HTTP status a broadcaster answers with (0: 200). mined and clean are the
// expected answer: for a broadcaster, the endpoint's EndpointStatus; for a
// tx-info record, Mined and Bound && !Mined.
type statusReplyCase struct {
	name, kind   string
	code         int
	body         string
	mined, clean bool
}

var (
	replyTxID = strings.Repeat("ab", 32)
	otherTxID = strings.Repeat("cd", 32)
)

// reply is a JSON object naming replyTxID, followed by fields.
func reply(fields string) string {
	if fields == "" {
		return `{"txid":"` + replyTxID + `"}`
	}
	return `{"txid":"` + replyTxID + `",` + fields + `}`
}

const seen = `"txStatus":"SEEN_ON_NETWORK"`

func statusReplyCases() []statusReplyCase {
	return []statusReplyCase{
		// Each mined word, and a status containing MINED.
		{"word-mined", "arc", 0, reply(`"txStatus":"MINED"`), true, false},
		{"word-immutable", "arc", 0, reply(`"txStatus":"IMMUTABLE"`), true, false},
		{"word-confirmed", "arc", 0, reply(`"txStatus":"CONFIRMED"`), true, false},
		{"word-stump", "arc", 0, reply(`"txStatus":"STUMP_PROCESSING"`), true, false},
		{"word-stale", "arc", 0, reply(`"txStatus":"MINED_IN_STALE_BLOCK"`), true, false},
		{"word-contains-mined", "arc", 0, reply(`"txStatus":"PRE_MINED_X"`), true, false},
		{"word-lower-padded", "arc", 0, reply(`"txStatus":" \tconfirmed\n"`), true, false},
		{"word-bsv-status-field", "bsv", 0, reply(`"status":"IMMUTABLE"`), true, false},
		{"word-info-status", "info", 0, reply(`"txStatus":"MINED"`), true, false},

		// Each block field alone, beside an otherwise clean status.
		{"height-positive", "arc", 0, reply(seen + `,"blockHeight":5`), true, false},
		{"height-key-height", "arc", 0, reply(seen + `,"height":5`), true, false},
		{"height-string", "arc", 0, reply(seen + `,"blockHeight":"900005"`), true, false},
		{"height-negative", "arc", 0, reply(seen + `,"blockHeight":-1`), true, false},
		{"height-fraction", "arc", 0, reply(seen + `,"blockHeight":0.5`), true, false},
		{"height-string-zero", "arc", 0, reply(seen + `,"blockHeight":"0"`), true, false},
		{"height-object", "arc", 0, reply(seen + `,"blockHeight":{}`), true, false},
		{"height-false", "arc", 0, reply(seen + `,"blockHeight":false`), true, false},
		{"height-zero", "arc", 0, reply(seen + `,"blockHeight":0`), false, true},
		{"height-null", "arc", 0, reply(seen + `,"blockHeight":null`), false, true},
		{"height-empty-string", "arc", 0, reply(seen + `,"blockHeight":""`), false, true},
		{"hash-nonempty", "arc", 0, reply(seen + `,"blockHash":"ab"`), true, false},
		{"hash-object", "arc", 0, reply(seen + `,"blockHash":{}`), true, false},
		{"hash-false", "arc", 0, reply(seen + `,"blockHash":false`), true, false},
		{"hash-empty", "arc", 0, reply(seen + `,"blockHash":""`), false, true},
		{"path-merklePath", "bsv", 0, reply(seen + `,"merklePath":"ab"`), true, false},
		{"path-merkle_path", "arc", 0, reply(seen + `,"merkle_path":"ab"`), true, false},
		{"confirmations-positive", "arc", 0, reply(seen + `,"confirmations":8`), true, false},
		{"confirmations-negative", "arc", 0, reply(seen + `,"confirmations":-1`), true, false},
		{"confirmations-string-zero", "arc", 0, reply(seen + `,"confirmations":"0"`), true, false},
		{"confirmations-object", "arc", 0, reply(seen + `,"confirmations":{}`), true, false},
		{"confirmations-false", "arc", 0, reply(seen + `,"confirmations":false`), true, false},
		{"confirmations-zero", "arc", 0, reply(seen + `,"confirmations":0`), false, true},
		{"info-confirmations", "info", 0, reply(`"confirmations":8`), true, false},
		{"info-height-string", "info", 0, reply(`"blockheight":"900005"`), true, false},
		{"info-blockhash-false", "info", 0, reply(`"blockhash":false`), true, false},

		// N1: a status that is not a JSON string: every string inside it.
		{"n1-array-immutable", "arc", 0, reply(`"txStatus":["IMMUTABLE"]`), true, false},
		{"n1-object-confirmed", "arc", 0, reply(`"txStatus":{"s":"CONFIRMED"}`), true, false},
		{"n1-array-mined", "arc", 0, reply(`"txStatus":["MINED"]`), true, false},
		{"n1-deep", "arc", 0, reply(`"txStatus":[{"a":[{"b":" mined "}]}]`), true, false},
		{"n1-object-key", "arc", 0, reply(`"txStatus":{"MINED":true}`), true, false},
		{"n1-escaped-array", "arc", 0, reply(`"txStatus":["\u004dINED"]`), true, false},
		{"n1-escaped-string", "arc", 0, reply(`"txStatus":"\u0049MMUTABLE"`), true, false},
		{"n1-bsv-status-array", "bsv", 0, reply(`"status":["IMMUTABLE"]`), true, false},
		{"n1-info-object", "info", 0, reply(`"txStatus":{"s":"CONFIRMED"}`), true, false},
		{"n1-array-not-mined", "arc", 0, reply(`"txStatus":["SEEN_ON_NETWORK"]`), false, false},
		{"n1-number", "arc", 0, reply(`"txStatus":12`), false, false},

		// N2: mined signs need no txid key; clean needs a bound object.
		{"n2-no-txid-mined", "arc", 0, `{"txStatus":"MINED","blockHeight":5}`, true, false},
		{"n2-no-txid-height", "arc", 0, `{"blockHeight":5}`, true, false},
		{"n2-no-txid-clean-status", "arc", 0, `{"txStatus":"SEEN_ON_NETWORK"}`, false, false},
		{"n2-info-no-txid", "info", 0, `{"confirmations":3}`, true, false},
		{"n2-padded-txid-mined", "arc", 0, `{"txid":" ` + replyTxID + ` ","txStatus":"MINED"}`, true, false},
		{"n2-padded-txid-clean", "arc", 0, `{"txid":" ` + replyTxID + `\t",` + seen + `}`, false, true},
		{"n2-upper-txid-clean", "arc", 0, `{"txid":"` + strings.ToUpper(replyTxID) + `",` + seen + `}`, false, true},
		{"n2-other-txid", "arc", 0, `{"txid":"` + otherTxID + `","txStatus":"MINED","blockHeight":5}`, false, false},
		{"n2-padded-other-txid", "arc", 0, `{"txid":" ` + strings.ToUpper(otherTxID) + ` ","txStatus":"MINED"}`, false, false},
		{"n2-garbage-txid", "arc", 0, `{"txid":"abc","txStatus":"MINED"}`, true, false},
		{"n2-number-txid", "arc", 0, `{"txid":5,"txStatus":"MINED"}`, true, false},
		{"n2-null-txid-clean-status", "arc", 0, `{"txid":null,` + seen + `}`, false, false},
		{"n2-array-mined", "arc", 0, `[` + reply(`"txStatus":"MINED"`) + `]`, true, false},
		{"n2-array-clean", "arc", 0, `[` + reply(seen) + `]`, false, false},
		{"n2-array-other-txid", "arc", 0, `[{"txid":"` + otherTxID + `","txStatus":"MINED"}]`, false, false},
		{"n2-array-no-txid", "arc", 0, `[{"blockHeight":5}]`, true, false},
		{"n2-array-second", "arc", 0, `[` + reply(seen) + `,{"txid":"` + otherTxID + `"},{"confirmations":2}]`, true, false},
		{"n2-array-string", "arc", 0, `["MINED"]`, true, false},
		{"n2-info-array", "info", 0, `[` + reply(`"blockhash":"ab"`) + `]`, true, false},
		{"n2-bom-mined", "arc", 0, "\xef\xbb\xbf" + reply(`"txStatus":"MINED"`), true, false},
		{"n2-bom-clean", "arc", 0, "\xef\xbb\xbf" + reply(seen), false, true},
		{"n2-bom-info-clean", "info", 0, "\xef\xbb\xbf" + reply(`"confirmations":0`), false, true},
		{"n2-concat-clean", "arc", 0, reply(seen) + reply(seen), false, false},
		{"n2-concat-second-height", "arc", 0, reply(seen) + `{"blockHeight":5}`, true, false},
		{"n2-concat-escaped", "arc", 0, reply(`"txStatus":"\u004dINED"`) + `{}`, true, false},
		{"n2-trailing-garbage-clean", "arc", 0, reply(seen) + "x", false, false},
		{"n2-trailing-garbage-mined", "bsv", 0, reply(`"status":"CONFIRMED"`) + " ]", true, false},
		{"n2-text-mined", "arc", 0, "txStatus: Mined", true, false},
		{"n2-text-zero-width", "arc", 0, "status: im\u200bmutable", true, false},
		{"n2-text-plain", "arc", 0, "Service Unavailable", false, false},
		{"n2-info-text", "info", 0, "confirmed in block", true, false},
		{"n2-scalar-string", "arc", 0, `"MINED"`, true, false},
		{"n2-scalar-null", "arc", 0, `null`, false, false},
		{"n2-empty", "arc", 0, ``, false, false},

		// N4: keys match with Unicode folding; format characters are dropped.
		{"n4-long-s-status", "arc", 0, reply(`"txStatuſ":"MINED"`), true, false},
		{"n4-long-s-confirmations", "arc", 0, reply(seen + `,"confirmationſ":8`), true, false},
		{"n4-long-s-hash", "arc", 0, reply(seen + `,"blockhaſh":"ab"`), true, false},
		{"n4-upper-keys-clean", "arc", 0, `{"TXID":"` + replyTxID + `","TXSTATUS":"SEEN_ON_NETWORK"}`, false, true},
		{"n4-zero-width-mined", "arc", 0, reply("\"txStatus\":\"MI\u200bNED\""), true, false},
		{"n4-zero-width-escaped", "arc", 0, reply(`"txStatus":"CONF\u200bIRMED"`), true, false},
		{"n4-zero-width-clean", "arc", 0, reply(`"txStatus":"SEEN_ON\u200b_NETWORK"`), false, true},

		// Repeated keys: mined in either copy; a repeated status never clean.
		{"repeat-status-mined-second", "arc", 0, reply(seen + `,"txStatus":"MINED"`), true, false},
		{"repeat-status-mined-first", "arc", 0, reply(`"txStatus":"MINED",` + seen), true, false},
		{"repeat-status-clean-twice", "arc", 0, reply(seen + `,` + seen), false, false},
		{"repeat-status-folded-key", "arc", 0, reply(seen + `,"TxStatuſ":"SEEN_ON_NETWORK"`), false, false},
		{"repeat-height-second", "arc", 0, reply(seen + `,"blockHeight":0,"blockHeight":5`), true, false},
		{"repeat-confirmations-first", "info", 0, reply(`"confirmations":8,"confirmations":0`), true, false},

		// Conflicting txid keys: never clean; mined only if none names another txid.
		{"txids-other-clean", "arc", 0, `{"txid":"` + replyTxID + `","txid":"` + otherTxID + `",` + seen + `}`, false, false},
		{"txids-other-mined", "arc", 0, `{"txid":"` + replyTxID + `","txid":"` + otherTxID + `","txStatus":"MINED"}`, false, false},
		{"txids-odd-clean", "arc", 0, `{"txid":"` + replyTxID + `","txid":5,` + seen + `}`, false, false},
		{"txids-odd-mined", "arc", 0, `{"txid":"` + replyTxID + `","txid":5,"txStatus":"MINED"}`, true, false},
		{"txids-same-twice-clean", "arc", 0, `{"txid":"` + replyTxID + `","TxId":"` + strings.ToUpper(replyTxID) + `",` + seen + `}`, false, true},

		// Non-200: mined read, never clean.
		{"code-503-mined", "arc", 503, reply(`"txStatus":"MINED"`), true, false},
		{"code-500-height", "bsv", 500, reply(`"blockHeight":5`), true, false},
		{"code-404-clean-body", "arc", 404, reply(seen), false, false},
		{"code-202-clean-body", "bsv", 202, reply(seen), false, false},

		// A 200 with an unrecognized or missing status: not clean.
		{"status-unknown", "arc", 0, reply(`"txStatus":"UNKNOWN"`), false, false},
		{"status-unrecognized", "arc", 0, reply(`"txStatus":"FOO"`), false, false},
		{"status-blank", "arc", 0, reply(`"txStatus":"  "`), false, false},
		{"status-null", "arc", 0, reply(`"txStatus":null`), false, false},
		{"status-missing", "arc", 0, reply(""), false, false},
		{"status-arc-unmapped-multiple", "arc", 0, reply(`"txStatus":"SEEN_MULTIPLE_NODES"`), false, false},
		{"status-bsv-mapped-multiple", "bsv", 0, reply(`"txStatus":"SEEN_MULTIPLE_NODES"`), false, true},
		{"status-bsv-rejected-no-detail", "bsv", 0, reply(`"txStatus":"REJECTED"`), false, false},
		{"status-bsv-rejected-detail", "bsv", 0, reply(`"txStatus":"REJECTED","extraInfo":"bad script"`), false, true},
		{"status-bsv-no-verdict", "bsv", 0, reply(`"txStatus":"REJECTED","extraInfo":"no network verdict"`), false, false},
		{"status-arc-rejected", "arc", 0, reply(`"txStatus":"REJECTED"`), false, true},
		{"info-bare-record", "info", 0, reply(""), false, true},

		// Item 4b: honest answers stay clean.
		{"honest-arc-seen", "arc", 0, `{"blockHash":"","blockHeight":0,"competingTxs":null,"extraInfo":"",` +
			`"merklePath":"","status":200,"timestamp":"2026-12-25T00:00:00Z","title":"OK",` + seen +
			`,"txid":"` + replyTxID + `"}`, false, true},
		{"honest-woc-mempool", "info", 0, `{"txid":"` + replyTxID + `","hash":"` + replyTxID + `","version":1,` +
			`"size":191,"locktime":0,"vin":[{"txid":"` + otherTxID + `","vout":0,"scriptSig":{"asm":"","hex":""},` +
			`"sequence":4294967295}],"vout":[{"value":0.0001,"n":0,"scriptPubKey":{"asm":"OP_DUP","hex":"76a9",` +
			`"reqSigs":1,"type":"pubkeyhash","addresses":["1abc"]}}],"blockhash":"","confirmations":0,"time":0}`,
			false, true},
	}
}
