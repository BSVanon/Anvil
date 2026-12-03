package doctor

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"strings"
)

type secretVariant struct {
	value     string
	substring bool
}

func containsKnownSecret(input Result, variants []secretVariant) bool {
	if len(variants) == 0 {
		return false
	}
	haystacks := []string{input.Summary}
	for _, value := range input.Fields {
		switch typed := value.(type) {
		case string:
			haystacks = append(haystacks, typed)
		case []string:
			haystacks = append(haystacks, typed...)
		case []any:
			for _, item := range typed {
				if text, ok := item.(string); ok {
					haystacks = append(haystacks, text)
				}
			}
		}
	}
	for _, secret := range variants {
		if secret.value == "" {
			continue
		}
		for _, haystack := range haystacks {
			if secret.substring && strings.Contains(haystack, secret.value) ||
				!secret.substring && containsWholeToken(haystack, secret.value) {
				return true
			}
		}
	}
	return false
}

func containsWholeToken(value, secret string) bool {
	for offset := 0; offset <= len(value)-len(secret); {
		index := strings.Index(value[offset:], secret)
		if index < 0 {
			return false
		}
		index += offset
		leftOK := index == 0 || !secretTokenByte(value[index-1])
		right := index + len(secret)
		rightOK := right == len(value) || !secretTokenByte(value[right])
		if leftOK && rightOK {
			return true
		}
		offset = index + 1
	}
	return false
}

func secretTokenByte(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9' || strings.ContainsRune("_-.~", rune(value))
}

func secretVariants(secrets []string) []secretVariant {
	seen := make(map[string]secretVariant)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if len(secret) < 4 {
			seen[secret] = secretVariant{value: secret}
			continue
		}
		digest := sha256.Sum256([]byte(secret))
		queryEscaped := url.QueryEscape(secret)
		pathEscaped := url.PathEscape(secret)
		values := []string{
			secret, hex.EncodeToString([]byte(secret)), queryEscaped, lowerPercentEncoding(queryEscaped),
			pathEscaped, lowerPercentEncoding(pathEscaped),
			base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawStdEncoding.EncodeToString([]byte(secret)),
			base64.URLEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret)),
			hex.EncodeToString(digest[:]), "sha256:" + hex.EncodeToString(digest[:]),
		}
		for _, value := range values {
			seen[value] = secretVariant{value: value, substring: true}
		}
	}
	result := make([]secretVariant, 0, len(seen))
	for _, value := range seen {
		result = append(result, value)
	}
	return result
}

func lowerPercentEncoding(value string) string {
	encoded := []byte(value)
	for i := 0; i+2 < len(encoded); i++ {
		if encoded[i] != '%' {
			continue
		}
		for j := i + 1; j <= i+2; j++ {
			if encoded[j] >= 'A' && encoded[j] <= 'F' {
				encoded[j] += 'a' - 'A'
			}
		}
		i += 2
	}
	return string(encoded)
}
