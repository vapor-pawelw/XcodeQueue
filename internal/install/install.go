package install

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"xcodequeue/internal/model"
)

const (
	SkillSource       = "integrations/shared/SKILL.md"
	InstructionSource = "integrations/shared/repository-instructions.md"
)

// Installer consumes the same paths from a checkout FS or the binary's embedded FS.
type Installer struct {
	Assets    fs.FS
	Manifests []model.InstallManifest
	TOML      *TOMLCodec
}

// TOMLCodec supplies a full TOML parser and encoder. Decode into a
// map[string]any with nested maps, []any arrays, and native TOML scalars.
type TOMLCodec struct {
	Unmarshal func([]byte, any) error
	Marshal   func(any) ([]byte, error)
}

type Conflict struct {
	Path       string
	Reason     string
	Resolution string
}

type TrustStep struct {
	Target      model.InstallTarget
	Instruction string
}

type Report struct {
	Changed                []string
	Unchanged              []string
	Backup                 string
	Archived               []string
	Edited                 []string
	Conflicts              []Conflict
	TrustSteps             []TrustStep
	RepositoryInstructions string
	preview                bool
}

type filePlan struct {
	content    []byte
	executable bool
	targets    []model.InstallTarget
}

type configPlan struct {
	format  model.ConfigFormat
	edits   []configEdit
	targets []model.InstallTarget
	private bool
}

type plan struct {
	files   map[string]filePlan
	configs map[string]configPlan
}

// Install applies the selected manifest(s) at a Git worktree root resolved by
// the caller. Report conflicts leave that path intact and may coexist with
// successful changes. A returned error may carry a partial report.
func (i Installer) Install(repositoryRoot, selector string) (Report, error) {
	return i.install(repositoryRoot, selector, nil)
}

func (i Installer) install(base, selector string, user *account) (Report, error) {
	root, err := os.OpenRoot(base)
	if err != nil {
		return Report{}, fmt.Errorf("open install directory: %w", err)
	}
	defer root.Close()
	lock, err := lockInstallRoot(root)
	if err != nil {
		return Report{}, err
	}
	defer lock.Close()
	return i.installLocked(root, selector, user)
}

func (i Installer) installLocked(root *os.Root, selector string, user *account) (Report, error) {
	report := Report{preview: user != nil && user.preview}
	p, err := i.plan(selector, &report, user)
	if err != nil {
		return Report{}, err
	}
	if user != nil {
		if err := user.prepare(root, &report); err != nil || len(report.Conflicts) != 0 {
			return report, err
		}
	}
	blocked := make(map[model.InstallTarget]string)
	for _, name := range sortedKeys(p.files) {
		file := p.files[name]
		conflictCount := len(report.Conflicts)
		if err := installFile(root, name, file, &report, user); err != nil {
			return report, fmt.Errorf("install %s: %w", name, err)
		}
		if len(report.Conflicts) != conflictCount {
			for _, target := range file.targets {
				if blocked[target] == "" {
					blocked[target] = name
				}
			}
		}
	}
	if user != nil {
		if err := user.save(root, &report); err != nil {
			return report, err
		}
	}
	for _, name := range sortedKeys(p.configs) {
		config := p.configs[name]
		var dependency string
		for _, target := range config.targets {
			if dependency = blocked[target]; dependency != "" {
				break
			}
		}
		if dependency != "" {
			report.conflict(name, fmt.Sprintf("required asset %s has a conflict", dependency),
				fmt.Sprintf("Resolve the conflict at %s and rerun xq install.", dependency))
			continue
		}
		if err := i.installConfig(root, name, config, &report); err != nil {
			return report, fmt.Errorf("install %s: %w", name, err)
		}
	}
	slices.Sort(report.Changed)
	slices.Sort(report.Unchanged)
	slices.SortFunc(report.Conflicts, func(a, b Conflict) int { return strings.Compare(a.Path, b.Path) })
	return report, nil
}

func (i Installer) plan(selector string, report *Report, user *account) (plan, error) {
	targets := []model.InstallTarget{model.InstallClaude, model.InstallCodex, model.InstallOpenCode}
	if selector != "all" {
		target := model.InstallTarget(selector)
		if !slices.Contains(targets, target) {
			return plan{}, fmt.Errorf("usage: xq install <claude|codex|opencode|all>")
		}
		targets = []model.InstallTarget{target}
	}
	if i.Assets == nil {
		return plan{}, fmt.Errorf("installer assets are unavailable")
	}
	skillName := SkillSource
	if user != nil {
		skillName = "integrations/shared/account-SKILL.md"
	}
	skill, err := fs.ReadFile(i.Assets, skillName)
	if err != nil {
		return plan{}, fmt.Errorf("load shared skill: %w", err)
	}
	if user == nil {
		instructions, err := fs.ReadFile(i.Assets, InstructionSource)
		if err != nil {
			return plan{}, fmt.Errorf("load repository instruction template: %w", err)
		}
		report.RepositoryInstructions = string(instructions)
	}

	p := plan{files: make(map[string]filePlan), configs: make(map[string]configPlan)}
	manifestFor := i.manifest
	if user != nil {
		manifestFor = user.manifest
	}
	for _, target := range targets {
		manifest, err := manifestFor(target)
		if err != nil {
			return plan{}, err
		}
		if manifest.TrustStep != "" {
			report.TrustSteps = append(report.TrustSteps, TrustStep{target, manifest.TrustStep})
		}
		if err := p.addFile(manifest.SkillDestination, skill, false, target); err != nil {
			return plan{}, err
		}
		for _, file := range manifest.Files {
			if !cleanPath(file.Source) {
				return plan{}, fmt.Errorf("%s manifest contains invalid asset source %q", target, file.Source)
			}
			content, err := fs.ReadFile(i.Assets, file.Source)
			if err != nil {
				return plan{}, fmt.Errorf("load %s asset: %w", target, err)
			}
			if user != nil && target == model.InstallOpenCode {
				content, err = accountPlugin(content)
				if err != nil {
					return plan{}, err
				}
			}
			if err := p.addFile(file.Destination, content, file.Executable, target); err != nil {
				return plan{}, err
			}
		}
		for _, config := range manifest.ConfigEdits {
			if !cleanPath(config.Path) {
				return plan{}, fmt.Errorf("%s manifest contains invalid config path %q", target, config.Path)
			}
			group := p.configs[config.Path]
			if group.format != "" && group.format != config.Format {
				return plan{}, fmt.Errorf("manifests specify different formats for %s", config.Path)
			}
			edit, err := i.prepareEdit(config)
			if err != nil {
				return plan{}, fmt.Errorf("%s manifest config %s: %w", target, config.Path, err)
			}
			group.format = config.Format
			group.private = user != nil
			group.edits = append(group.edits, edit)
			group.targets = append(group.targets, target)
			p.configs[config.Path] = group
		}
	}
	destinations := make(map[string]string)
	for _, name := range append(sortedKeys(p.files), sortedKeys(p.configs)...) {
		key := strings.ToLower(name)
		if previous, ok := destinations[key]; ok {
			return plan{}, fmt.Errorf("manifests declare overlapping destinations %q and %q", previous, name)
		}
		destinations[key] = name
	}
	for lower, name := range destinations {
		for parent := path.Dir(lower); parent != "."; parent = path.Dir(parent) {
			if previous, ok := destinations[parent]; ok {
				return plan{}, fmt.Errorf("manifests declare overlapping destinations %q and %q", previous, name)
			}
		}
	}
	return p, nil
}

func (i Installer) manifest(target model.InstallTarget) (model.InstallManifest, error) {
	var selected *model.InstallManifest
	for _, manifest := range i.Manifests {
		if manifest.Target != target {
			continue
		}
		if selected != nil {
			return model.InstallManifest{}, fmt.Errorf("multiple manifests supplied for %s", target)
		}
		selected = &manifest
	}
	if selected == nil {
		return model.InstallManifest{}, fmt.Errorf("no install manifest supplied for %s", target)
	}
	if selected.SchemaVersion != model.InstallManifestSchemaVersion {
		return model.InstallManifest{}, fmt.Errorf("%s install manifest has unsupported schema version %d", target, selected.SchemaVersion)
	}
	return *selected, nil
}

func (p plan) addFile(name string, content []byte, executable bool, target model.InstallTarget) error {
	if !cleanPath(name) {
		return fmt.Errorf("%s manifest contains invalid destination %q", target, name)
	}
	file, exists := p.files[name]
	if exists && (file.executable != executable || !bytes.Equal(file.content, content)) {
		return fmt.Errorf("manifests disagree on the content or executable mode of %s", name)
	}
	file.content, file.executable = content, executable
	file.targets = append(file.targets, target)
	p.files[name] = file
	return nil
}

func cleanPath(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00") && !strings.EqualFold(first, ".git")
}

func sortedKeys[V any](entries map[string]V) []string {
	keys := make([]string, 0, len(entries))
	for name := range entries {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	return keys
}

func (r *Report) conflict(name, reason, resolution string) {
	r.Conflicts = append(r.Conflicts, Conflict{name, reason, resolution})
}
