package messaging

// ValidateClientMessageID checks an ID a client chose: one to 256 printable
// ASCII bytes, the same rule a forwarded copy must meet.
func ValidateClientMessageID(id string) error {
	if id == "" || len(id) > MaxMessageIDBytes {
		return ErrInvalidMessageID
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return ErrInvalidMessageID
		}
	}
	return nil
}

// ValidateBox checks a message box name: present, at most 128 bytes, no
// control characters.
func ValidateBox(box string) error { return validateMessageBox(box) }

// ValidateRecipientKey checks a recipient is a compressed secp256k1 key.
func ValidateRecipientKey(recipient string) error {
	_, err := normalizeRecipient(recipient)
	return err
}

// ValidateSendContent checks the message box and body of a send, in the
// order the canonical server does, before any copy is stored.
func ValidateSendContent(box, body string) error {
	if err := validateMessageBox(box); err != nil {
		return err
	}
	if body == "" {
		return ErrInvalidMessageBody
	}
	if len(body) > MaxMessageBodyBytes {
		return ErrMessageBodyTooLarge
	}
	return nil
}
