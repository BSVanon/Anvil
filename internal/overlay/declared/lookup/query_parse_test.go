package lookup

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestWhitespaceOnlyQueryIsInvalid(t *testing.T) {
	service := &LookupService{declaration: fixtureDeclaration()}
	if _, err := service.parseQuery(nil); err != nil {
		t.Fatalf("empty query: %v", err)
	}
	_, err := service.parseQuery(json.RawMessage(" \n\t"))
	var queryError *Error
	if !errors.As(err, &queryError) || queryError.Code != CodeInvalidQuery {
		t.Fatalf("whitespace-only query error = %v, want invalid_query", err)
	}
}
