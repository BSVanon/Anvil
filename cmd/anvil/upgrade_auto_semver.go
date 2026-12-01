package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func semverCompare(a, b string) (int, error) {
	ap, err := parseSemverParts(a)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", a, err)
	}
	bp, err := parseSemverParts(b)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", b, err)
	}
	for i := 0; i < 3; i++ {
		if ap[i] < bp[i] {
			return -1, nil
		}
		if ap[i] > bp[i] {
			return 1, nil
		}
	}
	return 0, nil
}

func parseSemverParts(version string) ([3]uint64, error) {
	var parsed [3]uint64
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) != 3 {
		return parsed, errors.New("version must contain exactly three numeric components")
	}
	for i, part := range parts {
		if part == "" {
			return parsed, fmt.Errorf("component %d is empty", i+1)
		}
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return parsed, fmt.Errorf("component %d: %w", i+1, err)
		}
		parsed[i] = value
	}
	return parsed, nil
}
