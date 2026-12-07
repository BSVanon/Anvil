package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BurntSushi/toml"
)

const identityEnvHeader = "# Anvil node environment (rebuilt by identity export)\n"

var (
	identityEnvNameRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	identitySecondaryKeyRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)
	identityMemRE          = regexp.MustCompile(`^([0-9]{1,15}(B|KiB|MiB|GiB|TiB)?|off)$`)
	identityTOMLPosRE      = regexp.MustCompile(`toml: line ([0-9]+)`)
)

type identityEnvValues struct {
	WIF, SecondaryKey, Mem []byte
}

func (v *identityEnvValues) wipe() {
	wipeBytes(v.WIF)
	wipeBytes(v.SecondaryKey)
	wipeBytes(v.Mem)
}

func parseIdentityEnv(data []byte, allowExtras bool) (identityEnvValues, []string, error) {
	var values identityEnvValues
	var omitted []string
	seen := map[string]bool{}
	for i, line := range bytes.Split(data, []byte{'\n'}) {
		lineNo := i + 1
		if len(line) > 4096 {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s is over 4 KiB", lineNo, envLineName(line))
		}
		if bytes.IndexByte(line, 0) >= 0 || bytes.IndexByte(line, '\r') >= 0 || !utf8.Valid(line) {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s contains invalid text", lineNo, envLineName(line))
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		name := envLineName(line)
		if bytes.HasPrefix(line, []byte("export ")) || bytes.ContainsAny(line, "\\\"'") {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s has unsupported syntax", lineNo, name)
		}
		eq := bytes.IndexByte(line, '=')
		if eq < 1 {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s has unsupported syntax", lineNo, name)
		}
		rawName, value := line[:eq], line[eq+1:]
		name = string(rawName)
		if !identityEnvNameRE.Match(rawName) || !bytes.Equal(rawName, bytes.TrimSpace(rawName)) || len(value) != len(bytes.TrimSpace(value)) {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s has unsupported syntax", lineNo, envLineName(line))
		}
		allowed := name == "ANVIL_IDENTITY_WIF" || name == "ANVIL_TAAL_API_KEY" || name == "GOMEMLIMIT"
		if !allowed {
			if allowExtras {
				omitted = append(omitted, name)
				continue
			}
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s is not allowed", lineNo, name)
		}
		if bytes.Count(line, []byte{'='}) != 1 {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s has unsupported syntax", lineNo, name)
		}
		if seen[name] {
			values.wipe()
			return values, nil, fmt.Errorf("node env line %d variable %s is duplicated", lineNo, name)
		}
		seen[name] = true
		switch name {
		case "ANVIL_IDENTITY_WIF":
			if len(value) == 0 {
				values.wipe()
				return values, nil, fmt.Errorf("node env line %d variable %s is empty", lineNo, name)
			}
			values.WIF = append([]byte(nil), value...)
		case "ANVIL_TAAL_API_KEY":
			if !identitySecondaryKeyRE.Match(value) {
				values.wipe()
				return values, nil, fmt.Errorf("node env line %d variable %s is invalid", lineNo, name)
			}
			values.SecondaryKey = append([]byte(nil), value...)
		case "GOMEMLIMIT":
			if !identityMemRE.Match(value) {
				values.wipe()
				return values, nil, fmt.Errorf("node env line %d variable %s is invalid", lineNo, name)
			}
			values.Mem = append([]byte(nil), value...)
		}
	}
	if !seen["ANVIL_IDENTITY_WIF"] {
		values.wipe()
		return values, nil, errors.New("node env variable ANVIL_IDENTITY_WIF is required exactly once")
	}
	sort.Strings(omitted)
	return values, omitted, nil
}

func envLineName(line []byte) string {
	name := line
	if i := bytes.IndexByte(name, '='); i >= 0 {
		name = name[:i]
	}
	name = bytes.TrimSpace(bytes.TrimPrefix(name, []byte("export ")))
	if !identityEnvNameRE.Match(name) {
		return "<unknown>"
	}
	return string(name)
}

func buildIdentityEnv(v identityEnvValues) []byte {
	var out bytes.Buffer
	out.WriteString(identityEnvHeader)
	out.WriteString("ANVIL_IDENTITY_WIF=")
	out.Write(v.WIF)
	out.WriteByte('\n')
	if v.SecondaryKey != nil {
		out.WriteString("ANVIL_TAAL_API_KEY=")
		out.Write(v.SecondaryKey)
		out.WriteByte('\n')
	}
	if v.Mem != nil {
		out.WriteString("GOMEMLIMIT=")
		out.Write(v.Mem)
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func validateIdentitySites(data []byte) error {
	for i, raw := range bytes.Split(data, []byte{'\n'}) {
		lineNo := i + 1
		if bytes.IndexByte(raw, 0) >= 0 || bytes.IndexByte(raw, '\r') >= 0 || !utf8.Valid(raw) {
			return fmt.Errorf("gateway sites file line %d contains invalid text", lineNo)
		}
		line := strings.TrimSpace(string(raw))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 && len(fields) != 4 && !(len(fields) == 5 && fields[2] == "#" && fields[3] == "registered-by" && fields[4] != "") {
			return fmt.Errorf("gateway sites file line %d is invalid", lineNo)
		}
		if len(fields) == 4 {
			if _, err := sitesfile.ParsePin(fields[2], fields[3]); err != nil {
				return fmt.Errorf("gateway sites file line %d is invalid", lineNo)
			}
		}
		var ok bool
		switch strings.ToLower(fields[0]) {
		case "domain":
			_, ok = sitesfile.ValidateDomain(fields[1])
		case "origin":
			_, ok = sitesfile.ValidateOrigin(fields[1])
		}
		if !ok {
			return fmt.Errorf("gateway sites file line %d is invalid", lineNo)
		}
	}
	return nil
}

func validateIdentityConfig(data []byte, path string, exporting bool) (*config.Config, error) {
	cfg, err := config.Parse(data)
	if err != nil {
		return nil, safeIdentityConfigError(path, data, err)
	}
	var probe struct {
		Identity struct {
			WIF string `toml:"wif"`
		} `toml:"identity"`
	}
	md, err := toml.Decode(string(data), &probe)
	if err != nil {
		return nil, safeIdentityConfigError(path, data, err)
	}
	if md.IsDefined("identity", "wif") {
		suffix := ""
		if exporting {
			suffix = "; remove it on the old server and export again"
		}
		return nil, fmt.Errorf("settings file %s sets identity.wif%s", path, suffix)
	}
	return cfg, nil
}

func safeIdentityConfigError(path string, data []byte, err error) error {
	if sensitiveLine, sensitiveName := identitySensitiveSetting(data); sensitiveName != "" {
		// Only the line number is reported: a key name is not echoed, because
		// text typed where a key belongs could be the secret itself.
		if line, ok := identityConfigErrorPosition(err); ok {
			if line == sensitiveLine {
				return fmt.Errorf("settings file %s is invalid; line %d contains sensitive setting %s (value hidden)", path, sensitiveLine, sensitiveName)
			}
			return fmt.Errorf("settings file %s is invalid at line %d; details hidden because it holds sensitive setting %s", path, line, sensitiveName)
		}
		return fmt.Errorf("settings file %s is invalid; details hidden because it holds sensitive setting %s", path, sensitiveName)
	}
	lower := strings.ToLower(err.Error())
	for _, word := range []string{"token", "key", "secret", "password", "wif"} {
		if strings.Contains(lower, word) {
			return fmt.Errorf("settings file %s has an invalid sensitive setting containing %s (value hidden)", path, word)
		}
	}
	return fmt.Errorf("settings file %s is invalid: %w", path, err)
}

func identityConfigErrorPosition(err error) (int, bool) {
	var parseErr toml.ParseError
	if errors.As(err, &parseErr) {
		return parseErr.Position.Line, parseErr.Position.Line > 0
	}
	matches := identityTOMLPosRE.FindStringSubmatch(err.Error())
	if len(matches) == 0 {
		return 0, false
	}
	line, convErr := strconv.Atoi(matches[1])
	if convErr != nil || line < 1 {
		return 0, false
	}
	return line, true
}

func identitySensitiveSetting(data []byte) (int, string) {
	section := ""
	for i, raw := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(raw))
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.Trim(line, "[] ")
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 1 {
			continue
		}
		name := strings.TrimSpace(line[:eq])
		dotted := name
		if section != "" {
			dotted = section + "." + name
		}
		lower := strings.ToLower(dotted)
		for _, word := range []string{"token", "key", "secret", "password", "wif"} {
			if strings.Contains(lower, word) {
				return i + 1, dotted
			}
		}
	}
	return 0, ""
}

func identitySettingsDiff(oldData, newData []byte) ([]string, error) {
	oldValues, err := flattenedTOML(oldData)
	if err != nil {
		return nil, err
	}
	newValues, err := flattenedTOML(newData)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for name, old := range oldValues {
		if new, ok := newValues[name]; !ok || !reflect.DeepEqual(old, new) {
			names[name] = true
		}
	}
	for name, new := range newValues {
		if old, ok := oldValues[name]; !ok || !reflect.DeepEqual(old, new) {
			names[name] = true
		}
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

func flattenedTOML(data []byte) (map[string]any, error) {
	var decoded map[string]any
	if _, err := toml.Decode(string(data), &decoded); err != nil {
		return nil, err
	}
	result := map[string]any{}
	var walk func(string, any)
	walk = func(prefix string, value any) {
		if object, ok := value.(map[string]any); ok {
			for key, child := range object {
				name := key
				if prefix != "" {
					name = prefix + "." + key
				}
				walk(name, child)
			}
			return
		}
		result[prefix] = value
	}
	walk("", decoded)
	return result, nil
}

func readIdentityRegular(path, label string, max int64) ([]byte, os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect %s: %w", label, err)
	}
	if !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", label)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", label, err)
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", label, err)
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return nil, nil, fmt.Errorf("%s changed while it was opened", label)
	}
	if after.Size() > max {
		return nil, nil, fmt.Errorf("%s is over 8 MiB", label)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(data)) > max {
		wipeBytes(data)
		return nil, nil, fmt.Errorf("%s is over 8 MiB", label)
	}
	return data, after, nil
}
