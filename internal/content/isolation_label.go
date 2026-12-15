package content

import (
	"encoding/base32"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

const isolationTXIDLabelLength = 52

var isolationBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// EncodeLabel encodes a canonical display-order txid_vout outpoint as one DNS
// label. The 32 displayed txid bytes become 52 lowercase base32 characters.
func EncodeLabel(outpoint string) (string, error) {
	txid, voutText, ok := strings.Cut(outpoint, "_")
	if !ok || len(txid) != 64 || voutText == "" || strings.Contains(voutText, "_") {
		return "", errors.New("invalid outpoint")
	}
	txidBytes, err := hex.DecodeString(txid)
	if err != nil || strings.ToLower(txid) != txid {
		return "", errors.New("invalid outpoint txid")
	}
	vout, err := strconv.ParseUint(voutText, 10, 32)
	if err != nil || strconv.FormatUint(vout, 10) != voutText {
		return "", errors.New("invalid outpoint vout")
	}
	label := isolationBase32.EncodeToString(txidBytes) + "-" + voutText
	if len(label) > 63 {
		return "", errors.New("outpoint label exceeds DNS limit")
	}
	return label, nil
}

// DecodeLabel decodes the exact canonical form produced by EncodeLabel.
func DecodeLabel(label string) (string, error) {
	if len(label) < isolationTXIDLabelLength+2 || len(label) > 63 || label[isolationTXIDLabelLength] != '-' {
		return "", errors.New("invalid isolated content label")
	}
	encoded, voutText := label[:isolationTXIDLabelLength], label[isolationTXIDLabelLength+1:]
	for _, c := range encoded {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return "", errors.New("invalid isolated content label alphabet")
		}
	}
	txidBytes, err := isolationBase32.DecodeString(encoded)
	if err != nil || len(txidBytes) != 32 {
		return "", errors.New("invalid isolated content label txid")
	}
	vout, err := strconv.ParseUint(voutText, 10, 32)
	if err != nil || strconv.FormatUint(vout, 10) != voutText {
		return "", errors.New("invalid isolated content label vout")
	}
	outpoint := hex.EncodeToString(txidBytes) + "_" + voutText
	canonical, err := EncodeLabel(outpoint)
	if err != nil || canonical != label {
		return "", errors.New("invalid isolated content label")
	}
	return outpoint, nil
}
