package handles

import (
	"context"
	"encoding/json"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
)

// IsLaunchHandleSchema reports whether the revealed field names are servable.
func IsLaunchHandleSchema(revealed map[string]string) bool {
	_, domain := revealed["domain"]
	_, handle := revealed["handle"]
	_, userName := revealed["userName"]
	return domain && handle && (len(revealed) == 2 || len(revealed) == 3 && userName)
}

// CertificateBytes encodes a checked certificate and verifies the emitted bytes.
func CertificateBytes(ctx context.Context, c certificates.VerifiableCertificate) ([]byte, error) {
	c.DecryptedFields = nil
	body, err := json.Marshal(&c)
	if err != nil {
		return nil, err
	}
	var emitted certificates.VerifiableCertificate
	if err := json.Unmarshal(body, &emitted); err != nil {
		return nil, err
	}
	if err := emitted.Verify(ctx); err != nil {
		return nil, err
	}
	return body, nil
}
