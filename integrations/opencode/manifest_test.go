package opencode_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"xcodequeue/internal/model"
)

func TestManifest(t *testing.T) {
	data, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m model.InstallManifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion != model.InstallManifestSchemaVersion || m.Target != model.InstallOpenCode {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	// Plugin files are discovered from .opencode/plugins/ in V1 and V2, so the
	// manifest must not edit the user's opencode.json plugin arrays.
	if len(m.ConfigEdits) != 0 {
		t.Fatalf("expected no config edits, got %+v", m.ConfigEdits)
	}
	if m.SkillDestination != ".opencode/skills/xcodequeue/SKILL.md" || m.TrustStep == "" {
		t.Fatalf("unexpected skill destination or trust step: %+v", m)
	}
	if len(m.Files) != 1 || m.Files[0].Destination != ".opencode/plugins/xcodequeue.js" {
		t.Fatalf("unexpected files: %+v", m.Files)
	}
	// Source paths are repository-relative and exist.
	if _, err := os.Stat(filepath.Join("..", "..", m.Files[0].Source)); err != nil {
		t.Fatal(err)
	}
}

func TestAdapterEvents(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; run `node --test integrations/opencode` where it is available")
	}
	out, err := exec.Command(node, "--test", "xcodequeue.test.mjs").CombinedOutput()
	if err != nil {
		t.Fatalf("node tests failed: %v\n%s", err, out)
	}
}
