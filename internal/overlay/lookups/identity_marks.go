package lookups

func (code identityWithholdCode) valid() bool {
	switch code {
	case identityReplayedAfterSpend, identityRevelationRevoked, identityNotIdentity, identityRefused:
		return true
	default:
		return false
	}
}

func decodeIdentityWithheld(body []byte) (identityWithholdCode, bool) {
	members, ok := identityJSONMembers(body)
	var code identityWithholdCode
	if !ok || len(members) != 1 || !readIdentityMember(members["code"], &code) || !code.valid() {
		return "", false
	}
	return code, true
}

func decodeIdentityNotCurrent(body []byte) bool {
	return len(body) == 0
}

func decodeIdentityTombstone(body []byte) (identityTombstone, bool) {
	members, ok := identityJSONMembers(body)
	var mark identityTombstone
	if !ok || len(members) != 1 || !readIdentityMember(members["at"], &mark.At) || mark.At < 0 {
		return identityTombstone{}, false
	}
	return mark, true
}

// A present mark with an invalid value still withholds the output. Its empty
// code lets callers distinguish it from a valid mark.
func (w *identityWriter) readWithheld(suffix string) (code identityWithholdCode, present bool, err error) {
	return readIdentityWithheld(w.get, suffix)
}

func readIdentityWithheld(get func(string) ([]byte, error), suffix string) (code identityWithholdCode, present bool, err error) {
	body, err := get(identityWithheldPrefix + suffix)
	if err != nil || body == nil {
		return "", false, err
	}
	code, _ = decodeIdentityWithheld(body)
	return code, true, nil
}

func (w *identityWriter) requireUnwithheld(suffix string) error {
	_, present, err := w.readWithheld(suffix)
	if err == nil && present {
		return errIdentityWithheld
	}
	return err
}
