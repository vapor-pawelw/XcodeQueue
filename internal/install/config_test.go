package install

import (
	"encoding/json"
	"reflect"
	"testing"

	"xcodequeue/internal/model"
)

func TestConfigSetUsesLiteralKeysAndPreservesMode(t *testing.T) {
	installer, root := fixtureInstaller(t), t.TempDir()
	const name = ".codex/hooks.json"
	installer.Manifests[1].ConfigEdits = []model.InstallConfig{{
		Path: name, Format: model.ConfigJSON, Key: []string{"settings", "literal.key"},
		Action: model.ConfigSet, Value: json.RawMessage(`{"deep":[9007199254740993,true]}`),
	}}
	writeFixture(t, root, name, `{"settings":{"literal":{"key":"unrelated"}}}`)
	report, err := installer.Install(root, "codex")
	if err != nil || len(report.Conflicts) != 0 || len(report.Changed) != 3 {
		t.Fatalf("config set: %+v, %v", report, err)
	}

	snapshot := fileSnapshots(t, root, []string{name})[name]
	parsed, err := parseJSON(snapshot.content)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := lookup(parsed.value, []string{"settings", "literal.key", "deep", "0"})
	if !ok || got != json.Number("9007199254740993") || snapshot.info.Mode().Perm() != 0600 {
		t.Fatalf("literal path, number, or permissions changed: %s (%o)", snapshot.content, snapshot.info.Mode().Perm())
	}
}

func TestJSONCInvalidSyntaxIsNotRepaired(t *testing.T) {
	edit := configEdit{key: []string{"plugin"}, action: model.ConfigAppend, value: "xq"}
	for _, invalid := range []string{
		`{,}`, `{"plugin":[,]}`, `{"plugin":["other",,]}`, `{"plugin":[]} /*`, `{"plugin":[]} {}`,
	} {
		updated, conflict, err := editJSON([]byte(invalid), true, []configEdit{edit})
		if updated != nil || conflict == "" || err != nil {
			t.Errorf("expected a parse conflict for %q, got %q, %q, %v", invalid, updated, conflict, err)
		}
	}
}

func TestTOMLCodecReceivesNativeTypes(t *testing.T) {
	const original = "[feature]\nenabled = true\n"
	const encoded = "[feature]\nenabled = true\n\n[hook]\ncommands = ['other', 'queue']\nlimits = [2, 0.5]\n"
	originalDocument := func() map[string]any {
		return map[string]any{
			"feature": map[string]any{"enabled": true},
			"hook":    map[string]any{"commands": []any{"other"}},
		}
	}
	expectedDocument := func() map[string]any {
		doc := originalDocument()
		doc["hook"] = map[string]any{"commands": []any{"other", "queue"}, "limits": []any{int64(2), 0.5}}
		return doc
	}
	codec := &TOMLCodec{
		Unmarshal: func(raw []byte, target any) error {
			switch string(raw) {
			case original:
				*target.(*map[string]any) = originalDocument()
			case encoded:
				*target.(*map[string]any) = expectedDocument()
			default:
				t.Fatalf("unexpected TOML input %q", raw)
			}
			return nil
		},
		Marshal: func(value any) ([]byte, error) {
			if !reflect.DeepEqual(value, expectedDocument()) {
				t.Fatalf("unexpected TOML object: %#v", value)
			}
			return []byte(encoded), nil
		},
	}
	installer, root := fixtureInstaller(t), t.TempDir()
	installer.TOML = codec
	const name = ".codex/config.toml"
	installer.Manifests[1].ConfigEdits = []model.InstallConfig{
		{Path: name, Format: model.ConfigTOML, Key: []string{"hook", "commands"},
			Action: model.ConfigAppend, Value: json.RawMessage(`"queue"`)},
		{Path: name, Format: model.ConfigTOML, Key: []string{"hook", "limits"},
			Action: model.ConfigSet, Value: json.RawMessage(`[2,0.5]`)},
	}
	writeFixture(t, root, name, original)
	report, err := installer.Install(root, "codex")
	if err != nil || len(report.Conflicts) != 0 || len(report.Changed) != 3 || readFixture(t, root, name) != encoded {
		t.Fatalf("TOML install: %+v, %v", report, err)
	}
	report, err = installer.Install(root, "codex")
	if err != nil || len(report.Conflicts) != 0 || len(report.Unchanged) != 3 || len(report.Changed) != 0 {
		t.Fatalf("TOML rerun: %+v, %v", report, err)
	}
}
