package declared

import (
	"encoding/json"
	"math/big"
)

func validateNumericBounds(ctx validationContext, minimum, maximum *json.Number, typ, op string) error {
	if minimum == nil && maximum == nil {
		return ctx.fail(CodeInvalid, "%s requires min or max", op)
	}
	var minInt, maxInt *big.Int
	var err error
	if minimum != nil {
		minInt, err = parseInteger(*minimum, typ)
		if err != nil {
			return ctx.at("min").wrap(err)
		}
	}
	if maximum != nil {
		maxInt, err = parseInteger(*maximum, typ)
		if err != nil {
			return ctx.at("max").wrap(err)
		}
	}
	if minInt != nil && maxInt != nil && minInt.Cmp(maxInt) > 0 {
		return ctx.at("min").fail(CodeInvalid, "%s.min exceeds %s.max", op, op)
	}
	return nil
}

func validateNumberForType(ctx validationContext, number json.Number, typ string) error {
	_, err := parseInteger(number, typ)
	return ctx.wrap(err)
}

func parseInteger(number json.Number, typ string) (*big.Int, error) {
	if !validIntegerSyntax(number.String()) {
		return nil, fail(CodeInvalid, "numeric literal must be a base-10 integer with at most 20 digits")
	}
	value, ok := new(big.Int).SetString(number.String(), 10)
	if !ok {
		return nil, fail(CodeInvalid, "numeric literal must be a base-10 integer")
	}
	if typ == "int" {
		if !value.IsInt64() {
			return nil, fail(CodeInvalid, "numeric literal does not fit int64")
		}
	} else if value.Sign() < 0 || !value.IsUint64() {
		return nil, fail(CodeInvalid, "numeric literal does not fit uint64")
	}
	return value, nil
}

func validIntegerSyntax(value string) bool {
	if value == "" {
		return false
	}
	if value[0] == '-' || value[0] == '+' {
		value = value[1:]
	}
	if len(value) == 0 || len(value) > 20 {
		return false
	}
	for i := range value {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
