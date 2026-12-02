// Package declared defines version 1 of a bounded declarative overlay-topic language. Parse
// produces the only typed input later admission and lookup interpreters may consume. This comment
// is normative: “must”, “is”, and “refuses” are execution rules, not implementation advice.
//
// # File and identity
//
// A declaration is one UTF-8 JSON object, at most 64 KiB, with no duplicate key, unknown
// declaration member, trailing value, or container depth over 12. An unpaired-surrogate escape
// decodes to U+FFFD:
//
//	{
//	  "anvil_topic":1, "member_match":"exact", "manager":"tm_example", "service":"ls_example",
//	  "version":"1.0.0", "documentation":"text",
//	  "metadata":{"name":"name","shortDescription":"description"},
//	  "admission":{"scan":"all_outputs","rules":[],"spent_inputs":"remove"},
//	  "lookup":{}
//	}
//
// All shown top-level members are required. anvil_topic is exactly 1. Documentation is 1..16384
// bytes. Metadata name and shortDescription are required; optional version is nonempty; each is at
// most 256 bytes. Optional iconURL and informationURL are absolute HTTPS URLs of at most 2048
// bytes. They are inert strings and are never fetched.
//
// Manager and service follow BRC-87: tm_ or ls_, then lowercase-letter words separated by one
// underscore, no digit, trailing underscore, or doubled underscore, and at most 50 bytes total. A
// declaration has no path, contact host, key, or storage-prefix capability.
//
// # Admission and scripts
//
// Outputs are considered by increasing vout. first_match stops after the first complete
// rule/admit-target match. all_outputs collects all complete matches. Rules are tried in
// declaration order. If several matches target one vout, the lowest declaration-order rule wins and
// only its captures are kept; a tie within that rule uses the lowest source vout. Final admission
// events are in target-vout ascending order. A failed target condition is a failed rule and does
// not stop first_match.
//
// spent_inputs=remove returns every spent input outpoint that this topic had admitted in the
// removal set and returns none in the retention set. spent_inputs=retain returns those same
// outpoints in the retention set and none in the removal set. Other inputs appear in neither set.
//
// A rule has name matching [a-z0-9_]{1,32}, one script, optional satoshis, ordered captures,
// checks, and admit. It matches only if every stage succeeds. satoshis is {"eq":uint64} or an
// inclusive {"min":a,"max":b}.
//
// pushdrop has required fields_min/fields_max and is decoded by the pinned canonical decoder. It
// exposes locking_key and field[i]. Negative indexes count from the end. op_return has required
// safe and field bounds. safe=true requires OP_FALSE OP_RETURN; false also accepts bare OP_RETURN.
// After that framing, exactly these opcodes produce fields: OP_0 (0x00) produces empty bytes;
// 0x01..0x4b consume that many bytes; PUSHDATA1 (0x4c) consumes one unsigned length byte and its
// payload; and PUSHDATA2 (0x4d) consumes a little-endian uint16 length and its payload. Direct,
// PUSHDATA1, and PUSHDATA2 encodings need not be minimal. PUSHDATA4, OP_1NEGATE, OP_1 through
// OP_16, all other opcodes, and a truncated length or payload are non-pushes. trailing defaults
// refuse, under which a non-push refuses the rule. stop_at_nonpush exposes the fields already read
// and ignores the non-push and all later bytes. A field count outside fields_min..fields_max
// refuses. extra_fields defaults refuse; ignore instead stops after fields_max fields and ignores
// all remaining bytes without parsing them. Field counts and field indexes are at most 64.
//
// A template contains deterministic left-to-right parts:
//
//	{"hex":"lowercase hex"}
//	{"push":"slot","len":n}
//	{"push":"slot","len_min":a,"len_max":b}
//	{"push":"slot","len":n,"encoding":"any"}
//	{"raw":"slot","len":n}
//
// push encoding defaults minimal. encoding=any has the compiled script-reader meaning: OP_0 is
// empty bytes; OP_1..OP_16 are one byte 0x01..0x10; direct, PUSHDATA1, PUSHDATA2 little-endian, and
// PUSHDATA4 little-endian consume their payload whether minimal or not. No other opcode is a push.
// The declared length bounds still apply to the resulting payload. raw consumes bytes. Slots are
// unique capture-form names. trailing defaults to none; any permits unbound suffix bytes. There is
// no repetition or backtracking.
//
// A nested_template is a from modifier on an earlier bytes-like capture. It has template parts plus
// {"varint_push":"slot","len_max":n}, which consumes a one-byte length below 0xfd or 0xfd plus
// uint16 little-endian, followed by exactly that many bytes. The uint16 form may encode a value
// below 0xfd and is therefore allowed to be nonminimal. A first byte of 0xfe or 0xff, a missing
// uint16, or a payload shorter than the decoded length is a nonmatch. Only a nested template may
// use varint_push; len_min defaults to zero. Nested trailing is none or any with the ordinary
// template meaning. A nested-template operator may consume a value whose provenance includes an
// earlier nested-template operator. Provenance survives intermediate captures; at most two
// operators may occur in one chain. A third is cap_exceeded and names the chain cap. The operator
// yields the slot having the same name as the containing capture. Every level's parts, literal
// bytes, variable bytes, input bytes, and work count against the same per-rule and runtime budgets.
//
// admit is {"output":"self"} or {"output":"offset","offset":k} plus exactly one target condition,
// target_not_op_return or target_spendable; k is nonzero and -8..8, and self takes no condition.
// The target must exist. A condition set to false checks nothing. target_not_op_return:true refuses
// a target with either OP_RETURN framing. target_spendable:true refuses a target whose locking
// script is empty, starts with OP_RETURN (0x6a), or starts with OP_FALSE OP_RETURN (0x00 0x6a).
//
// # Capture sources and conversion
//
// captures is an ordered object. A name matches [a-z][a-z0-9_]{0,31} and may refer only to an
// earlier capture. from is exactly one of field, slot, locking_key:true, satoshis:true,
// script:true, admit_index:true, literal, or capture plus exactly one of range, json_path,
// nested_template, or delimited. A range is a half-open nonnegative raw-byte slice. A json_path has
// 1..8 string keys or nonnegative indexes. An operator's nonmatch is absent only for an optional
// capture; otherwise it fails the rule.
//
// delimited is {"start_hex":s,"end_hex":e,"max_scan":n,"search":m}. Its lowercase, nonempty markers
// are at most 64 bytes each, n is 1..65536, and search is required. It reads only the first n
// source bytes. search=bytes chooses the first start marker, then the first end marker beginning at
// or after the start marker's first byte, so the two may overlap, and retains the bytes from the
// start marker through the end marker. search=hex_text works on T, the lowercase hex text of those
// bytes, two characters per byte: s is the first offset in T of the start marker's hex text, at any
// character offset, even or odd; e is the first offset at or after s of the end marker's hex text,
// so the two may overlap; and the retained bytes are the hex decoding of T[s : e+2·len(end)].
// Odd-length text is a nonmatch; even-length text decodes at its own alignment, so markers at odd
// offsets yield the bytes that alignment spells. A missing marker is a nonmatch. delimited is a
// bounded byte operator, with no JSON or protocol meaning.
//
// Source bytes are retained exactly as follows. field, slot, locking_key, script, range, and nested
// slots retain the bytes consumed. A string literal retains its UTF-8 bytes. JSON strings selected
// by json_path retain their decoded UTF-8 bytes; selected JSON values used as json/json_any retain
// their canonical encoding. satoshis, admit_index, numeric literals, and selected JSON numbers are
// numeric sources and retain no bytes. Length modifiers apply to retained source bytes before
// conversion.
//
// satoshis is a uint64 value. admit_index is the nonnegative target vout. Numeric literal syntax is
// an optional sign and at most 20 decimal digits, with no fraction or exponent. Conversion to int
// requires int64 range; all other numeric types require uint64 range. uint_le from bytes reads 1..8
// little-endian bytes; from a numeric source it preserves that integer. varint from bytes requires
// one whole-value CompactSize; from numeric it preserves uint64. uint_string accepts a JSON string
// or number whose text is one or more ASCII digits within uint64, exactly as
// strconv.ParseUint(text, 10, 64) accepts. uint_text accepts those same inputs but retains their
// exact unquoted decimal text as a defined string. Both require leading_zeros, with no default:
// allow accepts leading zeros as ParseUint does; refuse makes text of two or more digits that
// starts with 0 malformed. No other type takes leading_zeros. int takes a JSON integer within
// int64.
//
// Other types are bytes (unchanged), utf8 (valid UTF-8), hex (lowercase source hex), pubkey (valid
// compressed 33-byte point), json (object or array), json_any (any JSON value), typed_record
// (defined below), https_url (absolute HTTPS, source <=4096 bytes), p2pkh_address (main-chain
// Base58Check address from 20 bytes), wallet_protocol (canonical protocol tuple), and certificate
// (canonical certificate object). json and json_any are each <=16 KiB, depth <=8, and duplicate-key
// free. Their canonical encoding is encoding/json.Marshal of the value decoded with
// encoding/json.Decoder.UseNumber: object keys use encoding/json's lexical ordering, strings use
// its escaping, arrays retain order, and number spelling is retained.
//
// typed_record has 1..16 ordered fields, each {"name":...,"type":...}, where type is string, int64,
// number, or raw. Its source must be retained bytes, at most 16 KiB; a json_path source is refused.
// It decodes exactly one JSON value with optional surrounding JSON whitespace; trailing
// non-whitespace is malformed. The top level is an object or null; every other kind is malformed.
// null produces the zero record. Fields are read by the JSON member rule below, and unknown members
// are ignored. string takes a JSON string. int64 takes a JSON number with no fraction or exponent
// within int64; -0 is 0. number takes a JSON number, or a JSON string whose content is a valid JSON
// number literal, and retains that literal's text; the empty string and text such as "007" are the
// wrong kind. raw takes any JSON value and retains the exact bytes of the last matching member, so
// a later null replaces an earlier value with null. A field no member set keeps its zero value:
// empty string, zero int64, absent number, or absent raw bytes. Canonical re-encoding emits every
// declared field in declaration order under its declared name; absent raw bytes encode as null.
//
// json_path may read typed_record fields and then traverse a raw field. Its first step on a
// typed_record selects the declared field the step matches by the member rule; a number field reads
// as a JSON number with the retained text. Steps inside a raw field, json, or json_any value decode
// as encoding/json decodes the value into nested Go values holding only the path: a struct pointer
// with one field per name step, a slice per index step, and a leaf taking the JSON kinds the
// capture type accepts. So every matching member applies in order; an object member continues the
// path and merges with earlier object members matched at that step; a null member resets the path
// below that step to absent; a null leaf keeps an earlier string or numeric leaf and otherwise
// makes the leaf null; and a matching member of another kind at any step makes the path malformed
// even when a later member would be valid.
//
// utf8 normalize defaults none and may be ascii_lower (A-Z only), unicode_upper, or unicode_lower;
// the Unicode modes are exactly strings.ToUpper and strings.ToLower. Conversion happens before
// normalization. A typed default is exactly one of hex, str, num, or json, is legal only with
// optional:true, and is converted as the declared type. It is used only for an absent source, never
// malformed present data. Its converted bytes are retained as above.
//
// For optional json_path, a missing member/index or a final null is absent. A wrong intermediate
// container, a present target of the wrong declared type, invalid JSON, or failed conversion is
// malformed. Malformed data fails that rule; it is never changed into absence and never silently
// admits the output.
//
// # JSON member rule
//
// member_match decides which JSON object member supplies a declared name in the query object, a
// typed_record, and every json_path name step, including inside a raw field. It defaults to exact.
// Member names and strings decode first. Each invalid UTF-8 byte becomes U+FFFD, one byte at a
// time. Under exact, a member matches only a byte-equal decoded declared name. Under case_fold, a
// member first matches an equal name, otherwise encoding/json's struct-field folding in the Go
// release go.mod pins: ASCII a-z maps to A-Z and every other rune maps to the smallest rune of its
// unicode.SimpleFold orbit. Thus the Kelvin sign folds like K and the long s like S.
//   - Declared names in one object are distinct under folding, so each member matches at most one
//     name in either mode. An exact member does not shadow a folded one. Unmatched members are unknown.
//   - Every matching member is applied in object order, and the last applied value wins.
//   - A matching member of the wrong kind, other than null, makes the whole object malformed, even
//     when a later member is valid.
//   - null leaves a string, integer, int64, or number value as it was, so it stays unset when no
//     earlier member set it. null resets a json or array query member, and replaces a raw field, as
//     defined where each is used.
//
// # Checks
//
// eq/in on an absent operand are false. Numeric captures compare mathematical integer values and
// only to numeric captures/literals. Capture-to-capture nonnumeric equality requires equal declared
// types. Bytes, pubkeys, and hex compare retained raw bytes, never displayed hex. Text compares
// normalized UTF-8 bytes. JSON-like values compare canonical JSON bytes. in has the same rules and
// at most 64 values. range bounds are inclusive.
//
// len counts retained bytes for bytes/pubkey/hex; normalized UTF-8 bytes for utf8/URL/address;
// shortest base-10 JSON integer bytes (including a minus) for numeric types; and canonical JSON
// bytes for json/json_any/protocol/certificate. present and exactly_one_present test post-default
// capture presence. hash160_eq takes a key, either a pubkey or a bytes capture of exactly 33 bytes,
// and an exactly 20-byte bytes capture; it is true when HASH160 of the key's bytes equals them. A
// bytes key is never checked as a curve point. brc42_signature and brc52_certificate use the pinned
// canonical crypto implementation. Signature data.fields is a guaranteed half-open field range;
// negative endpoints count from the end. Starting a crypto verification consumes one runtime crypto
// unit whether it succeeds or fails.
//
// ascii_shape accepts bytes or utf8 and matches the whole byte value. Its class form has
// len_min/len_max. Its segments form has 1..4 class or nonempty ASCII literal segments. Classes are
// hex=[0-9A-Fa-f], decimal=[0-9], upper_alnum=[A-Z0-9], and alnum=[A-Za-z0-9]. Only the final class
// segment may have unequal bounds, so matching is deterministic and has no backtracking.
//
// # Lookup indexes
//
// record lists stored captures; an absent capture remains absent and writes no index entry. Modes are
// exact, lower, and multi. normalize defaults to the capture normalization; lower needs a defined
// string and names ascii_lower or unicode_lower. A protocol tuple is a JSON array, not a string.
// multi requires a JSON array at admission; a non-array or object/array element refuses the output.
// Scalars are null, bool, number, and string. A multi number is a fractionless, exponentless int64
// JSON integer; -0 is 0 and K is n:<shortest decimal>. Other numbers refuse the output and are
// invalid_query in selectors. multi permits neither lower normalization nor unicode_equal_fold.
// One output may yield at most 64 elements per multi capture and 256 entries total; excess refuses it.
//
// The canonical value key K is ASCII tag plus payload: b:<lowercase raw hex> for bytes/pubkey;
// s:<UTF-8> for textual/hex/address values; n:<shortest base-10 integer> for numeric values;
// j:<canonical JSON> for JSON-like values; and, for multi-only bool/null, t:true, t:false, or
// z:null. Admission applies the index normalization to textual values before K. exact stores K.
// lower stores K after its named lowercase operation; multi stores one K per element. Traversal
// orders K byte-lexically, then the primary key byte-lexically. The primary key is <lowercase txid
// display hex>:<vout shortest decimal>.
// K is at most 65536 bytes; a longer K refuses the output and is invalid_query for a selector.
//
// # Query policy
//
// At the lookup-service contract, an empty body or JSON null is the empty query object; a route may
// reject null first. Otherwise the body is one JSON object of at most 16 KiB with optional surrounding
// whitespace.
// Another top-level kind, malformed JSON anywhere, a trailing value, or a limit below is invalid_query.
// This includes malformed JSON in unknown members. Members use the JSON member rule.
//
// Every named query member has a type. A selector uses string for textual, bytes, pubkey, address,
// and outpoint; integer for numeric; json for JSON-like; array for multi. ignored_fields accepts
// without effect at most 8 {"field","type"} members of those types. The list_all field, order_field,
// and multi_mode_field are strings; paging fields are integers. A string member takes a JSON string;
// integer takes a fractionless, exponentless int64 JSON number, with -0 equal to 0; json takes the
// value its capture type allows; array takes a JSON array. Another kind is invalid_query. null leaves
// string/integer as it was and resets json/array to unset.
// unknown_fields defaults refuse; ignore accepts unknown members of any kind without effect.
//
// A selector is present when its member is set. presence defaults present; nonempty also treats the
// empty string as absent. trim defaults none; unicode_space is exactly strings.TrimSpace and applies
// only to strings before presence, so with presence=nonempty whitespace-only is absent. normalize
// uses the four capture modes, applies next, and must equal the index mode. match defaults exact.
// unicode_equal_fold is exactly strings.EqualFold Unicode simple folding, needs every operand to be
// a defined string, and scans candidate records instead of probing an index.
//
// Except for outpoints below, a selector converts its display JSON by its capture type's admission
// rules except declared or built-in limits on retained source bytes, which bind admitted sources only.
// Bytes, pubkey, and hex take lowercase hex text; then selector normalization and K apply. Conversion
// refusal is invalid_query, including uppercase or odd-length hex, an invalid compressed pubkey, a bad address
// checksum, a disallowed JSON kind or size, or a negative unsigned value. Numeric members are int64,
// so a larger unsigned capture is unselectable. A multi selector takes scalar values of its capture's
// kind, at most 64 per array and 256 per query. multi_mode_field accepts all or any; else invalid_query.
// An address is version-0 20-byte Base58Check, canonically re-encoded after declared trimming; an
// invalid version, payload, or checksum is invalid_query.
//
// An outpoint selector has a required, nonempty outpoint_forms list containing unique underscore
// and/or dot. With underscore it compares the query with <txid>_<vout>; with dot, <txid>.<vout>.
// The stored txid is 64 display-hex characters and vout is its shortest unsigned decimal. The txid
// comparison is case-insensitive exactly as strings.EqualFold; the separator and vout text are
// exact. Consequently uppercase txid hex matches, while a leading-zero vout, an undeclared
// separator, or any other shape is a well-typed selector that matches no record. trim and presence
// run first.
//
// combine=first uses the first present selector. combine=and intersects every present selector;
// within each first_group only its first present member is effective. Exclusive groups reject joint
// presence. list_all has a string field/value and mode. bypass on an exact match ignores all
// selectors and satisfies require_selector. ignore accepts the member with no effect and never
// satisfies require_selector. A nonmatching list_all value is accepted with no effect. After those
// rules, require_selector with no effective selector is invalid_query.
//
// paging names integer limit_field and offset_field. paging.coerce defaults refuse. Under refuse,
// an unset limit uses default, and a nonpositive or over-max limit or a negative offset is
// invalid_query. Under clamp, an unset or nonpositive limit becomes default, a limit over max
// becomes max, and a negative offset becomes zero. The page holds the answers at positions offset
// through offset+limit-1 of the order; an offset at or past the end gives an empty page.
// hide_expired compares unix_seconds to the current whole second: value <= now is expired; an
// absent expiry never expires.
//
// # Order
//
// Selectors decide only which records answer. The order never depends on which selector, index, or
// scan found a record. order.mode is one of:
//   - primary_key: primary-key bytes ascending, so :10 precedes :2. It takes no tie.
//   - admitted_desc: admission time, newest first. admitted_asc: oldest first. In both, a record
//     with no admission time sorts after every record with one.
//   - index: the value key K of order.index ascending byte-lexically; a record with no entry in
//     that index sorts last. order.index is required when order.mode or any order_field mode is
//     index, names a declared non-multi index, and is refused otherwise.
//
// tie breaks equal admission times, equal K, and records without a value. It defaults
// outpoint_display: txid display hex ascending, then vout numerically. primary_key_lex compares
// primary-key bytes; a service's constant record prefix cannot affect it. Both tie modes ascend in
// every order. tie is refused when order.mode and every order_field mode are primary_key.
// order_field maps query strings to modes; order.mode applies when it is undeclared or unset, and
// an unknown value is invalid_query.
//
// A query may fetch at most 100000 distinct primary records, counting a record when any probe or
// scan fetches it and counting duplicates once. Attempting the 100001st answers query_too_broad and
// returns no page. Under primary_key order with no effective index-probing selector, the query
// scans primary records in primary-key order and stops at the first match after the page is full:
// offset+limit matches under paging, otherwise the route cursor plus 10000 matches. Records it
// never fetches are not counted. Every other query fetches all of its candidates before ordering.
// Without paging, an answer holds at most the first 10000 answers of the order after any route
// cursor; the 10000-output and 2 MiB answer caps and their route cursor apply as to every lookup.
//
// A live admission time is time.Now().UTC() at admission, truncated to a whole second: its
// Unix-seconds value. Reindexing never stamps a new one. Migration converts a stored admission time
// to whole Unix seconds once: an integer count of seconds is copied; text is parsed by time.Parse
// with time.RFC3339 and converted by Unix(), the whole second at or before it; empty or unparsable
// text gives no admission time.
//
// # Compatibility metadata
//
// legacy is {"metadata":"omit"} or metadata=fields with at most 32 ordered fields. A name is any
// unique JSON key of at most 64 UTF-8 bytes. Each field has exactly one capture, typed literal, or
// runtime source. runtime=outpoint emits "<lowercase display txid>_<vout shortest decimal>".
// runtime=admission_time emits UTC whole-second text using time.Unix(seconds,0).UTC().Format(time.RFC3339); a record with no admission time is absent.
// Keys are emitted in declaration order. An absent capture or runtime source emits null unless omit_if_absent=true,
// which omits the key. bytes/pubkey emit lowercase hex strings; hex/utf8/URL/address/uint_text emit
// strings; numeric types emit JSON integers; json/json_any and typed_record emit canonical JSON;
// protocol emits its canonical array and certificate its canonical object. metadata=omit emits no
// compatibility metadata object.
//
// # Work caps
//
// Static overflow is cap_exceeded and names the cap:
//
//	file 64 KiB; JSON depth 12; rules 8; template parts 64; template literal bytes 8 KiB;
//	one part len_max 64 KiB; variable bytes per template 256 KiB; captures 32/rule and
//	64/declaration; checks 16/rule and 32/declaration; crypto checks 4/declaration;
//	JSON-decoding captures 8/declaration; json_path 8/path and 128 total steps;
//	in.values 64; fields 64; record 16; indexes 8; selectors 12; ignored fields 8;
//	exclusive groups 8 with 8 members; typed_record fields 16; nested-template chain 2;
//	delimited marker 64 bytes and max_scan 64 KiB; legacy fields 32; paging.max 1000.
//
// These structural caps bound the parsed result; decode work is bounded by the 64-KiB file cap.
//
// At runtime, a locking script over 4 MiB is not evaluated or admitted. Transaction size is bounded
// by the node's submit and sync transport limits, and evaluation work grows linearly with its bytes.
// At most 64 crypto checks start per transaction and topic. Outputs and rules are evaluated in
// vout/declaration order; once exhausted, remaining outputs are not admitted for that topic. These
// limits, the 65536-byte K cap, multi limits, query limits, and candidate limit cannot be raised.
//
// # Intended bounds
//
// A declaration replacing a compiled service answers exactly as it does except below. Each entry
// names its input and both answers; a differential vector's bound member is one of these names.
//   - query object over 16 KiB. A query body over 16 KiB: compiled services decode and answer it;
//     declared answers invalid_query.
//   - more than 100000 candidate records. A query that must fetch more than 100000 stored records
//     under the Order counting rule, including a primary-key scan that a route cursor pushes past
//     that count: compiled services fetch them all and answer; declared answers query_too_broad
//     with no page. The route applies the cursor outside the service, so no vector carries the
//     cursor form.
//   - typed_record source over 16 KiB. Source bytes over 16 KiB: compiled services decode them;
//     declared treats the capture as malformed, so its rule fails and a later rule may still admit
//     the output.
//   - template part over 64 KiB. A template push longer than 65536 bytes, the largest len_max a
//     part may declare: compiled services read a push of any length; declared does not match the
//     template.
//   - locking script over 4 MiB. An output whose locking script is over 4 MiB, whether read by a
//     rule or checked as a target: compiled services evaluate it and may admit it; declared neither
//     evaluates nor admits it.
//   - stored admission time that is not whole UTC seconds. Migrated text other than RFC 3339 in UTC
//     with whole seconds, which compiled admission never stamps but a backfilled record may carry:
//     compiled services order by the text's bytes; declared orders by the converted seconds, with
//     unparsable text last. No vector carries it.
//
// These are not differences: the 10000-output and 2 MiB answer caps apply to both; paging max 500
// equals the compiled maximum; and delimited max_scan 65536 covers every payload a 0xfd varint push
// can carry.
//
// # Directory loading
//
// LoadDir stops after 4096 directory entries and refuses that whole directory as too_many_entries.
// Otherwise it retains the 129 lexically smallest names in bounded memory. It applies file rules
// to the first 64, names entries 65 through 128 as too_many_files, and if more remain adds one
// unnamed too_many_files refusal with the omitted count. Files are direct, not recursive; each is
// lstat'ed, opened O_NOFOLLOW|O_NONBLOCK, fstat'ed, and read through a 64-KiB bound. Symlinks,
// directories, FIFOs, sockets, devices, open races, and files that grow over the bound are
// unsafe_file. Safely read bytes receive their exact lowercase SHA-256 fingerprint.
//
// The filename is <manager>.json and must agree with manager. Caller-reserved names cover manager
// and service. Every otherwise-valid participant in a duplicate manager/service claim is
// duplicate_name; unrelated valid files load.
package declared
