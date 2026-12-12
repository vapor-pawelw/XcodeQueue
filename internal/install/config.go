package install

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"xcodequeue/internal/model"
)

type configEdit struct {
	key    []string
	action model.ConfigAction
	value  any
	match  []string
}

func (i Installer) prepareEdit(edit model.InstallConfig) (configEdit, error) {
	if len(edit.Key) == 0 {
		return configEdit{}, fmt.Errorf("key must name a config entry")
	}
	switch edit.Action {
	case model.ConfigSet:
		if len(edit.Match) != 0 {
			return configEdit{}, fmt.Errorf("match is only supported for append")
		}
	case model.ConfigAppend:
	default:
		return configEdit{}, fmt.Errorf("unknown config action %q", edit.Action)
	}
	node, err := parseJSON(edit.Value)
	if err != nil {
		return configEdit{}, fmt.Errorf("invalid edit value: %w", err)
	}
	value := node.value
	switch edit.Format {
	case model.ConfigJSON, model.ConfigJSONC:
	case model.ConfigTOML:
		if i.TOML == nil || i.TOML.Unmarshal == nil || i.TOML.Marshal == nil {
			return configEdit{}, fmt.Errorf("TOML codec is required for a TOML manifest")
		}
		value, err = tomlValue(value)
		if err != nil {
			return configEdit{}, err
		}
	default:
		return configEdit{}, fmt.Errorf("unknown config format %q", edit.Format)
	}
	if len(edit.Match) != 0 {
		if _, ok := lookup(value, edit.Match); !ok {
			return configEdit{}, fmt.Errorf("match path %q is missing from edit value", edit.Match)
		}
	}
	return configEdit{edit.Key, edit.Action, value, edit.Match}, nil
}

func tomlValue(value any) (any, error) {
	switch value := value.(type) {
	case nil:
		return nil, fmt.Errorf("TOML config values cannot contain null")
	case json.Number:
		if !strings.ContainsAny(string(value), ".eE") {
			n, err := value.Int64()
			if err != nil {
				return nil, fmt.Errorf("TOML config integer is out of range")
			}
			return n, nil
		}
		if n, err := value.Float64(); err == nil {
			return n, nil
		}
		return nil, fmt.Errorf("TOML config number is out of range")
	case map[string]any:
		for key, child := range value {
			converted, err := tomlValue(child)
			if err != nil {
				return nil, err
			}
			value[key] = converted
		}
	case []any:
		for index, child := range value {
			converted, err := tomlValue(child)
			if err != nil {
				return nil, err
			}
			value[index] = converted
		}
	}
	return value, nil
}

// insertion identifies one addition to an existing container. JSON uses it
// for a text splice and TOML applies it to the decoded document.
type insertion struct {
	container []string
	key       string
	value     any
	array     bool
}

func (edit configEdit) insertion(document map[string]any) (*insertion, string) {
	current := document
	for index, key := range edit.key {
		value, exists := current[key]
		if !exists {
			var added any = edit.value
			if edit.action == model.ConfigAppend {
				added = []any{added}
			}
			for j := len(edit.key) - 1; j > index; j-- {
				added = map[string]any{edit.key[j]: added}
			}
			return &insertion{container: edit.key[:index], key: key, value: added}, ""
		}

		if index == len(edit.key)-1 {
			return edit.atExisting(value)
		}
		next, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Sprintf("key path %q must be an object", edit.key[:index+1])
		}
		current = next
	}
	return nil, ""
}

func (edit configEdit) atExisting(value any) (*insertion, string) {
	if edit.action == model.ConfigSet {
		if valuesEqual(value, edit.value) {
			return nil, ""
		}
		return nil, fmt.Sprintf("key path %q already has a different value", edit.key)
	}
	array, ok := value.([]any)
	if !ok {
		return nil, fmt.Sprintf("key path %q must be an array", edit.key)
	}
	identity, _ := lookup(edit.value, edit.match)
	hook := slices.Equal(edit.match, []string{"hooks", "0", "command"})
	found := false
	for _, entry := range array {
		if valuesEqual(entry, edit.value) {
			if hook && found {
				return nil, fmt.Sprintf("array at key path %q already has duplicate XcodeQueue hooks", edit.key)
			}
			found = true
			continue
		}
		if len(edit.match) != 0 {
			existing, ok := lookup(entry, edit.match)
			if (ok && valuesEqual(existing, identity)) || (hook && containsHook(entry, identity)) {
				return nil, fmt.Sprintf("array at key path %q has a customized entry with the same identity at %q", edit.key, edit.match)
			}
		}
	}
	if found {
		return nil, ""
	}
	return &insertion{container: edit.key, value: edit.value, array: true}, ""
}

// A user can combine several commands in one matcher. An existing command
// at any position belongs to that customized matcher. Adding a second group
// would run the hook twice.
func containsHook(entry, command any) bool {
	group, _ := entry.(map[string]any)
	hooks, _ := group["hooks"].([]any)
	for _, value := range hooks {
		hook, _ := value.(map[string]any)
		if valuesEqual(hook["command"], command) {
			return true
		}
	}
	return false
}

func lookup(value any, keys []string) (any, bool) {
	for _, key := range keys {
		switch container := value.(type) {
		case map[string]any:
			var ok bool
			if value, ok = container[key]; !ok {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || index >= len(container) || strconv.Itoa(index) != key {
				return nil, false
			}
			value = container[index]
		default:
			return nil, false
		}
	}
	return value, true
}

func valuesEqual(left, right any) bool {
	switch left := left.(type) {
	case map[string]any:
		other, ok := right.(map[string]any)
		if !ok || len(left) != len(other) {
			return false
		}
		for key, value := range left {
			if compare, exists := other[key]; !exists || !valuesEqual(value, compare) {
				return false
			}
		}
		return true
	case []any:
		other, ok := right.([]any)
		if !ok || len(left) != len(other) {
			return false
		}
		for index, value := range left {
			if !valuesEqual(value, other[index]) {
				return false
			}
		}
		return true
	case json.Number:
		other, ok := right.(json.Number)
		if !ok || left == other {
			return ok
		}
		a, aOK := new(big.Rat).SetString(string(left))
		b, bOK := new(big.Rat).SetString(string(other))
		return aOK && bOK && a.Cmp(b) == 0
	default:
		return reflect.DeepEqual(left, right)
	}
}

func (i Installer) installConfig(root *os.Root, name string, plan configPlan, report *Report) error {
	existing, ready, err := inspectDestination(root, name, report)
	if !ready {
		return err
	}
	content := existing.content
	if existing.info == nil && plan.format != model.ConfigTOML {
		content = []byte("{\n}\n")
	}
	var updated []byte
	var conflict string
	if plan.format == model.ConfigTOML {
		updated, conflict, err = editTOML(i.TOML, content, plan.edits)
	} else {
		updated, conflict, err = editJSON(content, plan.format == model.ConfigJSONC, plan.edits)
	}
	if err != nil {
		return err
	}
	if conflict != "" {
		report.conflict(name, conflict,
			fmt.Sprintf("Edit %s to repair the config or move aside the conflicting entry, then rerun xq install.", name))
		return nil
	}
	if updated == nil {
		report.Unchanged = append(report.Unchanged, name)
		return nil
	}
	mode := os.FileMode(0644)
	if plan.private {
		mode = 0600
	}
	if existing.info != nil {
		mode = existing.info.Mode().Perm()
	}
	return recordWrite(root, name, existing, updated, mode, report)
}

func editTOML(codec *TOMLCodec, content []byte, edits []configEdit) ([]byte, string, error) {
	document := make(map[string]any)
	if err := codec.Unmarshal(content, &document); err != nil {
		return nil, fmt.Sprintf("invalid TOML config: %v", err), nil
	}
	changed := false
	for _, edit := range edits {
		add, conflict := edit.insertion(document)
		if conflict != "" {
			return nil, conflict, nil
		}
		if add == nil {
			continue
		}
		changed = true
		if add.array {
			key := add.container[len(add.container)-1]
			parent, _ := lookup(document, add.container[:len(add.container)-1])
			object := parent.(map[string]any)
			object[key] = append(object[key].([]any), add.value)
		} else {
			parent, _ := lookup(document, add.container)
			parent.(map[string]any)[add.key] = add.value
		}
	}
	if !changed {
		return nil, "", nil
	}
	encoded, err := codec.Marshal(document)
	return encoded, "", err
}
