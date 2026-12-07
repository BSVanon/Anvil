package storage

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

var sizeUnits = []struct {
	suffix string
	bytes  int64
}{
	{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
	{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
	{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1},
}

// ParseBytes reads a size such as "500G", "1.5 TB", "200GiB" or a plain
// byte count. Units are binary (1G = 1024^3 bytes), as FormatBytes prints.
func ParseBytes(text string) (int64, error) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(text), " ", ""))
	if clean == "" {
		return 0, fmt.Errorf("no size given")
	}
	multiplier := int64(1)
	for _, unit := range sizeUnits {
		if strings.HasSuffix(clean, unit.suffix) {
			clean, multiplier = strings.TrimSuffix(clean, unit.suffix), unit.bytes
			break
		}
	}
	value, err := strconv.ParseFloat(clean, 64)
	if err != nil || value <= 0 || math.IsInf(value, 0) || math.IsNaN(value) {
		return 0, fmt.Errorf("%q is not a size; try 500G or 2T", text)
	}
	total := value * float64(multiplier)
	if total >= math.MaxInt64 {
		return 0, fmt.Errorf("%q is too large", text)
	}
	if total < 1 {
		return 0, fmt.Errorf("%q is less than one byte; try 500G or 2T", text)
	}
	return int64(total), nil
}

// FormatBytes prints a byte count with a binary unit, such as "465.7G".
func FormatBytes(n int64) string {
	units := []struct {
		suffix string
		bytes  int64
	}{{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}}
	for _, unit := range units {
		if n >= unit.bytes {
			return strconv.FormatFloat(float64(n)/float64(unit.bytes), 'f', 1, 64) + unit.suffix
		}
	}
	return strconv.FormatInt(n, 10) + "B"
}
