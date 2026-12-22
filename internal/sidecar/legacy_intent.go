package sidecar

import "encoding/json"

// Legacy intent records predate the envelope binding slot.
type legacyIntentBindings [envelopeBinding][]string

// keyIntent is the v3.10.1 format used to finish an interrupted upgrade.
type keyIntent struct {
	Name, Instance, Secret string
	Edit                   string `json:",omitempty"`
	Bindings               *legacyIntentBindings
	PreviousBindings       *legacyIntentBindings `json:",omitempty"`
}

func keyIntentPath(path string) string { return path + ".pending-key" }

func readKeyIntent(path string) (keyIntent, error) {
	var intent keyIntent
	record := struct {
		*keyIntent
		Bindings, PreviousBindings json.RawMessage
	}{keyIntent: &intent}
	stamp, err := readJSON(keyIntentPath(path), &record, true)
	if err != nil {
		return keyIntent{}, errSecrets
	}
	if stamp == (fileStamp{}) {
		return intent, nil
	}
	if record.Bindings == nil || !ValidName(intent.Name) || !validHexToken(intent.Instance, 16) {
		return keyIntent{}, errSecrets
	}
	if intent.Edit == "" && !validHexToken(intent.Secret, 32) ||
		intent.Edit != "" && (!validHexToken(intent.Edit, 16) || intent.Secret != "") {
		return keyIntent{}, errSecrets
	}
	intent.Bindings, err = decodeIntentBindings(record.Bindings)
	if err != nil {
		return keyIntent{}, err
	}
	if record.PreviousBindings != nil {
		intent.PreviousBindings, err = decodeIntentBindings(record.PreviousBindings)
		if err != nil {
			return keyIntent{}, errSecrets
		}
	}
	return intent, nil
}

func decodeIntentBindings(data json.RawMessage) (*legacyIntentBindings, error) {
	var slots [][]string
	if json.Unmarshal(data, &slots) != nil || len(slots) != int(envelopeBinding) {
		return nil, errSecrets
	}
	var names [bindingKinds][]string
	copy(names[:], slots)
	if entryWithBindings(names).validateBindingNames() != nil {
		return nil, errSecrets
	}
	legacy := legacyIntentBindings(slots)
	return &legacy, nil
}
