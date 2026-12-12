// Package integrations embeds the worktree and account integrations for xq.
package integrations

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"

	"xcodequeue/internal/model"
)

//go:embed */manifest.json claude/pre-command.sh codex/pre-command.py opencode/xcodequeue.js shared/SKILL.md shared/account-SKILL.md shared/repository-instructions.md
var files embed.FS

// Load returns the embedded installer inputs with repository-relative asset keys.
func Load() (fs.FS, []model.InstallManifest, error) {
	paths, err := fs.Glob(files, "*/manifest.json")
	if err != nil {
		return nil, nil, err
	}
	manifests := make([]model.InstallManifest, 0, len(paths))
	for _, path := range paths {
		data, err := files.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		var manifest model.InstallManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return nil, nil, fmt.Errorf("decode embedded integrations/%s: %w", path, err)
		}
		manifests = append(manifests, manifest)
	}
	return assetsFS{}, manifests, nil
}

type assetsFS struct{}

func (assetsFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "integrations" {
		return files.Open(".")
	}
	path, ok := strings.CutPrefix(name, "integrations/")
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	file, err := files.Open(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return file, nil
}
