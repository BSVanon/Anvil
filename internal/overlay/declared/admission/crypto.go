package admission

import (
	"bytes"
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func (e *evaluation) startCrypto() error {
	if err := contextError(e.ctx); err != nil {
		return err
	}
	if e.cryptoCount >= maxCryptoChecks {
		return errCryptoLimit
	}
	e.cryptoCount++
	return nil
}

func (e *evaluation) checkBRC42(check declared.Check, script scriptMatch, captures declared.Captures) (bool, error) {
	if err := e.startCrypto(); err != nil {
		return false, err
	}
	if e.manager.verifier == nil || check.Protocol == nil || check.KeyID == nil || check.Counterparty == nil || check.Data == nil || check.Signature == nil {
		return false, nil
	}
	protocol, ok := resolveProtocol(*check.Protocol, captures)
	if !ok {
		return false, nil
	}
	keyID, ok := resolveKeyID(*check.KeyID, captures)
	if !ok {
		return false, nil
	}
	counterparty, ok := resolveCounterparty(*check.Counterparty, captures)
	if !ok {
		return false, nil
	}
	signatureValue, present := captures.Get(*check.Signature)
	if !present || signatureValue.Type != "bytes" {
		return false, nil
	}
	signature, err := ec.ParseDERSignature(signatureValue.Bytes)
	if err != nil {
		return false, nil
	}
	data, ok := signedFields(script.fields, check.Data.Fields)
	if !ok {
		return false, nil
	}
	encryption := wallet.EncryptionArgs{ProtocolID: protocol, KeyID: keyID, Counterparty: counterparty}
	result, err := e.manager.verifier.VerifySignature(e.ctx, wallet.VerifySignatureArgs{
		EncryptionArgs: encryption,
		Data:           data,
		Signature:      signature,
	}, "")
	if contextErr := contextError(e.ctx); contextErr != nil {
		return false, contextErr
	}
	if err != nil || result == nil || !result.Valid {
		return false, nil
	}
	if check.DerivedKeyEqualsLocking != nil && *check.DerivedKeyEqualsLocking {
		derived, err := e.manager.verifier.GetPublicKey(e.ctx, wallet.GetPublicKeyArgs{EncryptionArgs: encryption}, "")
		if contextErr := contextError(e.ctx); contextErr != nil {
			return false, contextErr
		}
		if err != nil || derived == nil || derived.PublicKey == nil || !bytes.Equal(derived.PublicKey.Compressed(), script.lockingKey) {
			return false, nil
		}
	}
	return true, nil
}

func (e *evaluation) checkBRC52(check declared.Check, captures declared.Captures) (bool, error) {
	if err := e.startCrypto(); err != nil {
		return false, err
	}
	value, present := capture(captures, check.A)
	if !present || value.Type != "certificate" {
		return false, nil
	}
	var certificate certificates.Certificate
	if json.Unmarshal(value.JSON, &certificate) != nil {
		return false, nil
	}
	if err := certificate.Verify(e.ctx); err != nil {
		if contextErr := contextError(e.ctx); contextErr != nil {
			return false, contextErr
		}
		return false, nil
	}
	return true, nil
}

func resolveProtocol(ref declared.ProtocolRef, captures declared.Captures) (wallet.Protocol, bool) {
	if ref.Literal != nil {
		return wallet.Protocol{
			SecurityLevel: wallet.SecurityLevel(ref.Literal.SecurityLevel),
			Protocol:      ref.Literal.Name,
		}, true
	}
	if ref.Capture == nil {
		return wallet.Protocol{}, false
	}
	value, present := captures.Get(*ref.Capture)
	if !present || value.Type != "wallet_protocol" {
		return wallet.Protocol{}, false
	}
	var protocol wallet.Protocol
	if json.Unmarshal(value.JSON, &protocol) != nil {
		return wallet.Protocol{}, false
	}
	return protocol, true
}

func resolveKeyID(ref declared.StringRef, captures declared.Captures) (string, bool) {
	if ref.Str != nil {
		return *ref.Str, true
	}
	if ref.Capture == nil {
		return "", false
	}
	value, present := captures.Get(*ref.Capture)
	return value.Text, present && value.Type == "utf8"
}

func resolveCounterparty(ref declared.CounterpartyRef, captures declared.Captures) (wallet.Counterparty, bool) {
	if ref.Anyone {
		return wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true
	}
	value, present := captures.Get(ref.Capture)
	if !present || value.Type != "pubkey" {
		return wallet.Counterparty{}, false
	}
	publicKey, err := ec.ParsePubKey(value.Bytes)
	if err != nil {
		return wallet.Counterparty{}, false
	}
	return wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: publicKey}, true
}

func signedFields(fields [][]byte, endpoints []int) ([]byte, bool) {
	if len(endpoints) != 2 {
		return nil, false
	}
	start := normalizeIndex(endpoints[0], len(fields))
	end := normalizeIndex(endpoints[1], len(fields))
	if start < 0 || end < start || end > len(fields) {
		return nil, false
	}
	total := 0
	for _, field := range fields[start:end] {
		total += len(field)
	}
	data := make([]byte, 0, total)
	for _, field := range fields[start:end] {
		data = append(data, field...)
	}
	return data, true
}
