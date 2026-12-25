package declared

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/chainnet"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// ConvertedValue is the canonical result of applying a declared capture type.
// Exactly one representation is populated, except that hex also retains Bytes.
type ConvertedValue struct {
	Type  string
	Bytes []byte
	Text  string
	Uint  *uint64
	Int   *int64
	JSON  json.RawMessage
	Bool  *bool
	Null  bool
}

// ConvertCaptureValue applies the same conversion used by admission to source.
// capture supplies the declared type and all conversion parameters. memberMatch
// is used by typed_record conversion; its zero value means exact.
func ConvertCaptureValue(capture Capture, memberMatch MemberMatch, source []byte) (ConvertedValue, error) {
	return convertCaptureValue(capture, memberMatch, source, admissionConversion)
}

type conversionPurpose uint8

const (
	admissionConversion conversionPurpose = iota
	selectorConversion
	borrowedAdmissionConversion
)

func convertCaptureValue(capture Capture, memberMatch MemberMatch, source []byte, purpose conversionPurpose) (ConvertedValue, error) {
	// Retained-source size limits live behind this purpose switch so new
	// source-size checks are admission-only by default.
	switch purpose {
	case admissionConversion, borrowedAdmissionConversion:
		if err := checkRetainedSourceSize(capture, source); err != nil {
			return ConvertedValue{}, err
		}
	case selectorConversion:
		// Selector display values still apply every non-size conversion rule.
	default:
		return ConvertedValue{}, fail(CodeInvalid, "conversion purpose is invalid")
	}
	if memberMatch == "" {
		memberMatch = MemberMatchExact
	}
	converted := ConvertedValue{Type: capture.Type}
	switch capture.Type {
	case "bytes":
		converted.Bytes = convertedBytes(source, purpose)
	case "utf8":
		if !utf8.Valid(source) {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Text = normalizeText(string(source), capture.Normalize)
	case "hex":
		converted.Bytes = convertedBytes(source, purpose)
		converted.Text = hex.EncodeToString(source)
	case "pubkey":
		if len(source) != 33 {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		key, err := ec.ParsePubKey(source)
		if err != nil || !bytes.Equal(key.Compressed(), source) {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Bytes = convertedBytes(source, purpose)
	case "uint_le":
		value, ok := littleEndianUint(source)
		if !ok {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Uint = &value
	case "varint":
		value, ok := compactSize(source)
		if !ok {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Uint = &value
	case "uint_string", "uint_text":
		value, err := convertUnsignedText(capture, source)
		if err != nil {
			return ConvertedValue{}, err
		}
		if capture.Type == "uint_string" {
			converted.Uint = &value
		} else {
			converted.Text = string(source)
		}
	case "int":
		if !validIntegerSyntax(string(source)) || len(source) > 21 {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		value, err := strconv.ParseInt(string(source), 10, 64)
		if err != nil {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Int = &value
	case "json", "json_any":
		canonical, err := convertJSON(source, capture.Type == "json")
		if err != nil {
			return ConvertedValue{}, err
		}
		converted.JSON = canonical
	case "typed_record":
		canonical, err := convertTypedRecord(capture, memberMatch, source)
		if err != nil {
			return ConvertedValue{}, err
		}
		converted.JSON = canonical
	case "https_url":
		if !utf8.Valid(source) {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		parsed, err := url.Parse(string(source))
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Text = string(source)
	case "p2pkh_address":
		if len(source) != 20 {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		address, err := script.NewAddressFromPublicKeyHash(source, chainnet.Active().MainnetAddresses())
		if err != nil {
			return ConvertedValue{}, conversionFailure(capture.Type)
		}
		converted.Text = address.AddressString
	case "wallet_protocol":
		canonical, err := convertWalletProtocol(source)
		if err != nil {
			return ConvertedValue{}, err
		}
		converted.JSON = canonical
	case "certificate":
		canonical, err := convertCertificate(source)
		if err != nil {
			return ConvertedValue{}, err
		}
		converted.JSON = canonical
	default:
		return ConvertedValue{}, conversionFailure(capture.Type)
	}
	return converted, nil
}

func convertedBytes(source []byte, purpose conversionPurpose) []byte {
	if purpose == borrowedAdmissionConversion {
		return source
	}
	return bytes.Clone(source)
}

func checkRetainedSourceSize(capture Capture, source []byte) error {
	if err := checkConvertedLength(capture, source); err != nil {
		return err
	}
	switch capture.Type {
	case "json", "json_any":
		if len(source) > maxCaptureJSON {
			return fail(CodeCapExceeded, "capture JSON cap is 16384 bytes")
		}
	case "typed_record":
		if len(source) > maxCaptureJSON {
			return conversionFailure(capture.Type)
		}
	case "https_url":
		if len(source) > 4096 {
			return conversionFailure(capture.Type)
		}
	}
	return nil
}

func conversionFailure(typ string) error {
	return fail(CodeInvalid, "value does not convert to capture type")
}

func checkConvertedLength(capture Capture, source []byte) error {
	length := uint64(len(source))
	if capture.Len != nil && length != *capture.Len {
		return conversionFailure(capture.Type)
	}
	if capture.LenMin != nil && length < *capture.LenMin {
		return conversionFailure(capture.Type)
	}
	if capture.LenMax != nil && length > *capture.LenMax {
		return conversionFailure(capture.Type)
	}
	return nil
}

func normalizeText(value, mode string) string {
	switch mode {
	case "ascii_lower":
		data := []byte(value)
		for i, char := range data {
			if 'A' <= char && char <= 'Z' {
				data[i] += 'a' - 'A'
			}
		}
		return string(data)
	case "unicode_upper":
		return strings.ToUpper(value)
	case "unicode_lower":
		return strings.ToLower(value)
	default:
		return value
	}
}

func littleEndianUint(source []byte) (uint64, bool) {
	if len(source) < 1 || len(source) > 8 {
		return 0, false
	}
	var padded [8]byte
	copy(padded[:], source)
	return binary.LittleEndian.Uint64(padded[:]), true
}

func compactSize(source []byte) (uint64, bool) {
	if len(source) == 0 {
		return 0, false
	}
	switch source[0] {
	case 0xfd:
		if len(source) != 3 {
			return 0, false
		}
		return uint64(binary.LittleEndian.Uint16(source[1:])), true
	case 0xfe:
		if len(source) != 5 {
			return 0, false
		}
		return uint64(binary.LittleEndian.Uint32(source[1:])), true
	case 0xff:
		if len(source) != 9 {
			return 0, false
		}
		return binary.LittleEndian.Uint64(source[1:]), true
	default:
		return uint64(source[0]), len(source) == 1
	}
}

func encodeCompactSize(value uint64) []byte {
	switch {
	case value < 0xfd:
		return []byte{byte(value)}
	case value <= 0xffff:
		out := []byte{0xfd, 0, 0}
		binary.LittleEndian.PutUint16(out[1:], uint16(value))
		return out
	case value <= 0xffffffff:
		out := []byte{0xfe, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(out[1:], uint32(value))
		return out
	default:
		out := []byte{0xff, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint64(out[1:], value)
		return out
	}
}

func convertUnsignedText(capture Capture, source []byte) (uint64, error) {
	if len(source) == 0 {
		return 0, conversionFailure(capture.Type)
	}
	for _, char := range source {
		if char < '0' || char > '9' {
			return 0, conversionFailure(capture.Type)
		}
	}
	if capture.LeadingZeros == "refuse" && len(source) > 1 && source[0] == '0' {
		return 0, conversionFailure(capture.Type)
	}
	value, err := strconv.ParseUint(string(source), 10, 64)
	if err != nil {
		return 0, conversionFailure(capture.Type)
	}
	return value, nil
}

func convertJSON(source []byte, objectOrArray bool) (json.RawMessage, error) {
	if !utf8.Valid(source) {
		return nil, conversionFailure("json")
	}
	isObject, err := scanJSONFragment(source, maxCaptureJSONDepth)
	if err != nil {
		return nil, conversionFailure("json")
	}
	trimmed := bytes.TrimSpace(source)
	if objectOrArray && !isObject && (len(trimmed) == 0 || trimmed[0] != '[') {
		return nil, conversionFailure("json")
	}
	dec := json.NewDecoder(bytes.NewReader(source))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, conversionFailure("json")
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return nil, conversionFailure("json")
	}
	return canonical, nil
}

func convertWalletProtocol(source []byte) (json.RawMessage, error) {
	if !utf8.Valid(source) {
		return nil, conversionFailure("wallet_protocol")
	}
	var tuple []json.RawMessage
	if err := decodeStrict(source, &tuple); err != nil || len(tuple) != 2 {
		return nil, conversionFailure("wallet_protocol")
	}
	var protocol wallet.Protocol
	if err := decodeStrict(tuple[0], &protocol.SecurityLevel); err != nil {
		return nil, conversionFailure("wallet_protocol")
	}
	if err := decodeStrict(tuple[1], &protocol.Protocol); err != nil {
		return nil, conversionFailure("wallet_protocol")
	}
	name := protocol.Protocol
	if protocol.SecurityLevel < 0 || protocol.SecurityLevel > 2 || len(name) < 5 || len(name) > 400 ||
		name != strings.TrimSpace(strings.ToLower(name)) || strings.Contains(name, "  ") ||
		!protocolNameRE.MatchString(name) || strings.HasSuffix(name, " protocol") {
		return nil, conversionFailure("wallet_protocol")
	}
	canonical, err := json.Marshal(protocol)
	if err != nil {
		return nil, conversionFailure("wallet_protocol")
	}
	return canonical, nil
}

func convertCertificate(source []byte) (json.RawMessage, error) {
	if !utf8.Valid(source) {
		return nil, conversionFailure("certificate")
	}
	var raw map[string]json.RawMessage
	if err := decodeStrict(source, &raw); err != nil {
		return nil, conversionFailure("certificate")
	}
	for _, required := range []string{"type", "serialNumber", "subject", "certifier", "revocationOutpoint", "fields"} {
		if _, exists := raw[required]; !exists {
			return nil, conversionFailure("certificate")
		}
	}
	var certificate certificates.Certificate
	if err := decodeStrict(source, &certificate); err != nil {
		return nil, conversionFailure("certificate")
	}
	for _, encoded := range []string{string(certificate.Type), string(certificate.SerialNumber)} {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(decoded) != 32 {
			return nil, conversionFailure("certificate")
		}
	}
	canonical, err := json.Marshal(&certificate)
	if err != nil {
		return nil, conversionFailure("certificate")
	}
	return canonical, nil
}
