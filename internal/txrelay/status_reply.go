package txrelay

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode"
)

// StatusReply is one status answer about a txid, read leniently by
// ReadStatusReply. Only the offline-recovery status check reads answers this
// way (QueryStatusEachContext, SetStatusObserver and spv's OriginalStatus);
// the broadcast walk and its status paths keep their typed parse.
type StatusReply struct {
	// Bound: the body is one JSON object, at least one txid key is a string
	// naming the txid (whitespace trimmed, any letter case), and no txid key
	// holds anything else. Clean needs it; mined does not.
	Bound bool
	// Mined: the answer indicates mined in any form, whatever the other
	// fields' types (statusIndicatesMined, presentHeight, presentBlock,
	// presentConfirmations), unless a txid key in it names a different txid.
	Mined bool

	status    string // normalized txStatus, else status, when it is a JSON string
	extraInfo string // extraInfo when it is a JSON string
	extraSet  bool
}

// replyKeys are the fields the detector reads. A key in a reply matches one
// with strings.EqualFold, as encoding/json matches field names, so
// "txStatuſ" is txStatus. Every other key is ignored.
var replyKeys = []string{"txid", "txstatus", "status", "blockheight", "height", "blockhash",
	"merklepath", "merkle_path", "confirmations", "extrainfo"}

// rawMinedWords are the words a body that is not one JSON value is scanned
// for: each is a mined status (minedStatus), and MINED_IN_STALE_BLOCK
// contains MINED.
var rawMinedWords = []string{"MINED", "IMMUTABLE", "CONFIRMED", "STUMP_PROCESSING"}

// ReadStatusReply reads a status-capable source's reply about txid: an ARC
// or bsv-broadcaster status reply, or a tx-info record. A leading UTF-8 BOM
// is dropped.
//
//   - One JSON object: its keys match the known names case-insensitively, and
//     every value of a repeated key is read; any value that indicates mined
//     counts, unless a txid key names a different txid.
//   - A top-level JSON array: each element object is read the same way, and
//     any other element as a status value (every string inside it); an array
//     is never bound.
//   - Any other single JSON value is read as a status value; never bound.
//   - A body that is not one JSON value (empty, concatenated values, trailing
//     garbage, not JSON): never bound; mined when any value decoded before the
//     break indicates mined, or when the whole text, normalized as a status
//     is, contains a mined word.
//
// Mined signs are read only from the top-level fields of the reply (and of
// the elements of a top-level array), never from nested objects: walking
// them would read a tx-info record's vin[].txid parents and misbind them. A
// status value of any JSON type is the one exception: every string inside it,
// at any depth, is tested.
func ReadStatusReply(body []byte, txid string) StatusReply {
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	values, whole := jsonValues(body)
	if whole {
		return readValue(values[0], txid)
	}
	reply := StatusReply{Mined: containsMinedWord(normalizeStatus(string(body)))}
	for _, value := range values {
		reply.Mined = reply.Mined || readValue(value, txid).Mined
	}
	return reply
}

// jsonValues decodes body as a stream of JSON values; whole reports exactly
// one value and nothing after it.
func jsonValues(body []byte) ([]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	var values []json.RawMessage
	for {
		var value json.RawMessage
		err := dec.Decode(&value)
		if err == io.EOF {
			return values, len(values) == 1
		}
		if err != nil {
			return values, false
		}
		values = append(values, value)
	}
}

// readValue reads one JSON value: an object, a top-level array of replies,
// or any other value as a status value.
func readValue(value json.RawMessage, txid string) StatusReply {
	switch trimmed := bytes.TrimSpace(value); {
	case len(trimmed) > 0 && trimmed[0] == '{':
		return readObject(trimmed, txid)
	case len(trimmed) > 0 && trimmed[0] == '[':
		var elements []json.RawMessage
		if json.Unmarshal(trimmed, &elements) != nil {
			return StatusReply{}
		}
		var reply StatusReply
		for _, element := range elements {
			if inner := bytes.TrimSpace(element); len(inner) > 0 && inner[0] == '{' {
				reply.Mined = reply.Mined || readObject(inner, txid).Mined
			} else {
				reply.Mined = reply.Mined || statusIndicatesMined(element)
			}
		}
		return reply
	default:
		return StatusReply{Mined: statusIndicatesMined(trimmed)}
	}
}

// readObject reads one JSON object's top-level fields.
func readObject(body []byte, txid string) StatusReply {
	fields, ok := objectFields(body)
	if !ok {
		return StatusReply{}
	}
	var reply StatusReply
	named, foreign, odd := false, false, false
	for _, raw := range fields["txid"] {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			odd = true
			continue
		}
		switch value = strings.TrimSpace(value); {
		case strings.EqualFold(value, txid):
			named = true
		case isTxID(value):
			foreign = true
		default:
			odd = true
		}
	}
	reply.Bound = named && !foreign && !odd
	if foreign {
		return reply
	}
	for _, key := range []string{"txstatus", "status"} {
		for _, raw := range fields[key] {
			reply.Mined = reply.Mined || statusIndicatesMined(raw)
		}
	}
	for _, key := range []string{"blockheight", "height"} {
		for _, raw := range fields[key] {
			reply.Mined = reply.Mined || presentHeight(raw)
		}
	}
	for _, key := range []string{"blockhash", "merklepath", "merkle_path"} {
		for _, raw := range fields[key] {
			reply.Mined = reply.Mined || presentBlock(raw)
		}
	}
	for _, raw := range fields["confirmations"] {
		reply.Mined = reply.Mined || presentConfirmations(raw)
	}
	reply.status = replyStatus(fields)
	if values := fields["extrainfo"]; len(values) == 1 {
		reply.extraSet = json.Unmarshal(values[0], &reply.extraInfo) == nil
	}
	return reply
}

// isTxID: 64 hexadecimal characters, so the value names some txid.
func isTxID(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil
}

// objectFields splits one JSON object into its values by known key
// (replyKeys, matched with strings.EqualFold); other keys are dropped.
func objectFields(body []byte) (map[string][]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := map[string][]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		for _, known := range replyKeys {
			if strings.EqualFold(key, known) {
				fields[known] = append(fields[known], value)
			}
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	return fields, true
}

// normalizeStatus removes all Unicode whitespace and format characters
// (unicode.Cf, such as U+200B) and folds case.
func normalizeStatus(status string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, status))
}

// minedStatus is a normalized status the code already reads as mined:
// arcStatusClaimsBlock's MINED, IMMUTABLE and CONFIRMED (network_acceptance.go),
// arcLifecycleOrder's MINED_IN_STALE_BLOCK (arc_walk_result.go), and any status
// containing MINED. STUMP_PROCESSING may or may not mean in a block
// (UNCERTAIN): this check counts it as mined, failing closed (fix 6).
func minedStatus(normalized string) bool {
	return arcStatusClaimsBlock(normalized) || strings.Contains(normalized, "MINED") ||
		normalized == "STUMP_PROCESSING"
}

// containsMinedWord: the normalized text contains one of rawMinedWords.
func containsMinedWord(normalized string) bool {
	for _, word := range rawMinedWords {
		if strings.Contains(normalized, word) {
			return true
		}
	}
	return false
}

// statusIndicatesMined reads a status value of any JSON type: every string
// inside it (array elements, object keys and values, at any depth), its JSON
// escapes decoded, is normalized and tested against the mined words.
func statusIndicatesMined(raw json.RawMessage) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return containsMinedWord(normalizeStatus(string(raw)))
	}
	return anyStringMined(value)
}

func anyStringMined(value any) bool {
	switch v := value.(type) {
	case string:
		return minedStatus(normalizeStatus(v))
	case []any:
		for _, element := range v {
			if anyStringMined(element) {
				return true
			}
		}
	case map[string]any:
		for key, element := range v {
			if minedStatus(normalizeStatus(key)) || anyStringMined(element) {
				return true
			}
		}
	}
	return false
}

// presentHeight: a height that is not null, not a numeric 0 and not "".
func presentHeight(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value != "null" && value != `""` && !numericZero(value)
}

// presentBlock: a block hash or merkle path that is not null and not "".
func presentBlock(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value != "null" && value != `""`
}

// presentConfirmations: confirmations that are not null and not a numeric 0.
func presentConfirmations(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value != "null" && !numericZero(value)
}

func numericZero(value string) bool {
	number, err := strconv.ParseFloat(value, 64)
	return err == nil && number == 0
}

// replyStatus is the normalized txStatus, else status, when that one value
// is a JSON string; "" otherwise (missing, null, another type, repeated).
func replyStatus(fields map[string][]json.RawMessage) string {
	values := fields["txstatus"]
	if len(values) == 0 {
		values = fields["status"]
	}
	var status string
	if len(values) != 1 || json.Unmarshal(values[0], &status) != nil {
		return ""
	}
	return normalizeStatus(status)
}

// BroadcasterClean reports a broadcaster's HTTP 200 reply that is clean:
// bound, with no mined indication, and a status in the existing mapping's
// non-mined list. For bsv-broadcaster the status is first mapped as its
// status query maps it (mapBSVStatus), and a REJECTED needs verdict detail,
// as queryBSVBroadcaster requires. UNKNOWN, blank, null, a missing status and
// any unrecognized status are no answer.
func (r StatusReply) BroadcasterClean(kind string) bool {
	if !r.Bound || r.Mined || r.status == "" {
		return false
	}
	status := r.status
	if kind == BroadcasterBSVBroadcaster {
		status = mapBSVStatus(status, r.extraInfo)
		if status == "REJECTED" && (!r.extraSet || strings.TrimSpace(r.extraInfo) == "") {
			return false
		}
	}
	return recognizedNotMined(status)
}

// recognizedNotMined is the existing mapping's non-mined statuses:
// arcLifecycleOrder's entries other than UNKNOWN and the mined ones
// (arc_walk_result.go), and REJECTED (classifyHistoricalStatus,
// finalBroadcastStatus). Nothing is added to the mapping.
func recognizedNotMined(status string) bool {
	if status == "REJECTED" {
		return true
	}
	_, known := arcLifecycleOrder[status]
	return known && status != "UNKNOWN" && !minedStatus(status)
}
