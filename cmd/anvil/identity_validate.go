package main

import (
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"

	"github.com/BurntSushi/toml"
)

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
