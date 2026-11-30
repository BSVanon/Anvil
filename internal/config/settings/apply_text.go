package settings

import (
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

// ApplyText applies one assignment without re-rendering the document. It keeps
// comments and ordering, but deliberately refuses edits that require a TOML
// concrete-syntax tree.
func ApplyText(text string, assignment Assignment) (string, error) {
	table, leaf, ok := splitKey(assignment.Key)
	if !ok {
		return "", fmt.Errorf("invalid config key %q", assignment.Key)
	}
	lines := strings.Split(text, "\n")
	if hasArrayTable(lines, assignment.Key) {
		return "", fmt.Errorf("%s uses an [[array-of-tables]] header; edit by hand", assignment.Key)
	}

	section := ""
	tableLine := -1
	for i, line := range lines {
		if name, array, ok := tableHeader(line); ok {
			section = name
			if !array && section == table {
				tableLine = i
			}
			continue
		}
		if section != table || assignmentName(line) != leaf {
			continue
		}
		if !singleLineAssignment(table, line) {
			return "", fmt.Errorf("%s has a multi-line value; edit by hand", assignment.Key)
		}
		lines[i] = replaceAssignmentLine(line, leaf, assignment.Literal)
		return strings.Join(lines, "\n"), nil
	}

	newLine := leaf + " = " + assignment.Literal
	if tableLine >= 0 {
		lines = insertLine(lines, tableLine+1, newLine)
		return strings.Join(lines, "\n"), nil
	}
	return appendTable(lines, table, newLine), nil
}

// UnsetText removes one single-line assignment while preserving the rest of
// the document. A missing key is a no-op.
func UnsetText(text, key string) (string, error) {
	table, leaf, ok := splitKey(key)
	if !ok {
		return "", fmt.Errorf("invalid config key %q", key)
	}
	lines := strings.Split(text, "\n")
	if hasArrayTable(lines, key) {
		return "", fmt.Errorf("%s uses an [[array-of-tables]] header; edit by hand", key)
	}
	section := ""
	for i, line := range lines {
		if name, _, ok := tableHeader(line); ok {
			section = name
			continue
		}
		if section != table || assignmentName(line) != leaf {
			continue
		}
		if !singleLineAssignment(table, line) {
			return "", fmt.Errorf("%s has a multi-line value; edit by hand", key)
		}
		lines = append(lines[:i], lines[i+1:]...)
		return strings.Join(lines, "\n"), nil
	}
	return text, nil
}

func splitKey(key string) (string, string, bool) {
	i := strings.LastIndex(key, ".")
	if i <= 0 || i == len(key)-1 {
		return "", "", false
	}
	return key[:i], key[i+1:], true
}

func tableHeader(line string) (name string, array, ok bool) {
	code := strings.TrimSpace(stripInlineComment(line))
	if strings.HasPrefix(code, "[[") && strings.HasSuffix(code, "]]") {
		return strings.TrimSpace(code[2 : len(code)-2]), true, true
	}
	if strings.HasPrefix(code, "[") && strings.HasSuffix(code, "]") {
		return strings.TrimSpace(code[1 : len(code)-1]), false, true
	}
	return "", false, false
}

func hasArrayTable(lines []string, key string) bool {
	for _, line := range lines {
		name, array, ok := tableHeader(line)
		if ok && array && name == key {
			return true
		}
	}
	return false
}

func assignmentName(line string) string {
	code := strings.TrimSpace(stripInlineComment(line))
	name, _, ok := strings.Cut(code, "=")
	if !ok {
		return ""
	}
	return strings.TrimSpace(name)
}

func singleLineAssignment(table, line string) bool {
	var decoded map[string]any
	_, err := toml.Decode("["+table+"]\n"+strings.TrimSpace(line)+"\n", &decoded)
	return err == nil
}

func replaceAssignmentLine(line, leaf, literal string) string {
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	comment := inlineComment(line)
	replaced := indent + leaf + " = " + literal
	if comment != "" {
		replaced += " " + strings.TrimSpace(comment)
	}
	return replaced
}

func stripInlineComment(line string) string {
	if i := commentIndex(line); i >= 0 {
		return line[:i]
	}
	return line
}

func inlineComment(line string) string {
	if i := commentIndex(line); i >= 0 {
		return line[i:]
	}
	return ""
}

func commentIndex(line string) int {
	var quote rune
	escaped := false
	for i, r := range line {
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			continue
		}
		if r == '#' {
			return i
		}
	}
	return -1
}

func insertLine(lines []string, at int, line string) []string {
	lines = append(lines, "")
	copy(lines[at+1:], lines[at:])
	lines[at] = line
	return lines
}

func appendTable(lines []string, table, assignment string) string {
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	lines = append(lines, "["+table+"]", assignment, "")
	return strings.Join(lines, "\n")
}
