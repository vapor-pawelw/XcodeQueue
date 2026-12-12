package install

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"xcodequeue/internal/model"
)

const (
	accountHelper = model.AccountHelper
	accountRecord = ".local/share/xcodequeue/agents/installed.json"
)

// InstallGlobal installs under HOME once for the selected client(s). No working
// copy or agent executable is consulted. In particular, a global hook must not
// import a script from the project in which the user happens to launch it.
func (i Installer) InstallGlobal(home, selector, executable string) (Report, error) {
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" || !filepath.IsAbs(executable) {
		return Report{}, errors.New("account installation needs an absolute home directory and xq executable")
	}
	user := &account{home: filepath.Clean(home), executable: executable}
	return i.install(user.home, selector, user)
}

type account struct {
	home       string
	executable string
	record     destination
	receipt    accountReceipt
	preview    bool
	hasAssets  bool
}

type accountReceipt struct {
	Version int               `json:"version"`
	Files   map[string]string `json:"sha256"`
}

func (u *account) configDir(key, fallback string) (string, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	// The setup review grants access to the user's account. Don't silently
	// write into another account or a project-relative config directory.
	dir, err := filepath.Rel(u.home, value)
	if err != nil || !cleanPath(dir) || strings.ContainsAny(dir, "\r\n") || filepath.Clean(value) != strings.TrimRight(value, "/") {
		return "", fmt.Errorf("%s must be an absolute directory inside HOME for xq install --global", key)
	}
	return filepath.ToSlash(dir), nil
}

func (u *account) manifest(target model.InstallTarget) (model.InstallManifest, error) {
	m := model.InstallManifest{Target: target, SchemaVersion: model.InstallManifestSchemaVersion}
	const skill = "skills/xcodequeue/SKILL.md"
	var config, matcher string
	switch target {
	case model.InstallCodex:
		dir, err := u.configDir("CODEX_HOME", ".codex")
		if err != nil {
			return m, err
		}
		m.SkillDestination = path.Join(".agents", skill)
		config, matcher = path.Join(dir, "hooks.json"), "^Bash$"
		m.TrustStep = "Restart Codex CLI. In a trusted project, use /hooks to review and trust the user PreToolUse hook."
	case model.InstallClaude:
		dir, err := u.configDir("CLAUDE_CONFIG_DIR", ".claude")
		if err != nil {
			return m, err
		}
		m.SkillDestination = path.Join(dir, skill)
		config, matcher = path.Join(dir, "settings.json"), "Bash"
		m.TrustStep = "Restart Claude Code and review the user PreToolUse hook in /hooks. Workspace trust still applies."
	case model.InstallOpenCode:
		var dir string
		var err error
		if os.Getenv("OPENCODE_CONFIG_DIR") != "" {
			dir, err = u.configDir("OPENCODE_CONFIG_DIR", "")
		} else {
			dir, err = u.configDir("XDG_CONFIG_HOME", ".config")
			dir = path.Join(dir, "opencode")
		}
		if err != nil {
			return m, err
		}
		m.SkillDestination = path.Join(dir, skill)
		m.Files = []model.InstallFile{{
			Source:      "integrations/opencode/xcodequeue.js",
			Destination: path.Join(dir, "plugins/xcodequeue.js"),
		}}
		m.TrustStep = "Review the user plugin and restart OpenCode to load it."
		return m, nil
	default:
		return m, fmt.Errorf("unknown account install target %q", target)
	}
	value, err := json.Marshal(map[string]any{
		"matcher": matcher,
		"hooks": []any{map[string]any{
			"type":    "command",
			"command": `"$HOME/` + accountHelper + `" hook pre-tool-use`,
			"timeout": 10,
		}},
	})
	if err != nil {
		return m, err
	}
	m.ConfigEdits = []model.InstallConfig{{
		Path: config, Format: model.ConfigJSON, Key: []string{"hooks", "PreToolUse"},
		Action: model.ConfigAppend, Value: value, Match: []string{"hooks", "0", "command"},
	}}
	return m, nil
}

// Share the tested OpenCode V1/V2 adapter. The user plugin resolves the same
// private executable as the two Bash hooks, even without xq on PATH.
func accountPlugin(source []byte) ([]byte, error) {
	original := []byte(`const xq = env.XQ_BIN || "xq"`)
	result := []byte("  return response\n")
	if bytes.Count(source, original) != 1 || bytes.Count(source, result) != 1 {
		return nil, errors.New("cannot bind the OpenCode plugin to the account helper")
	}
	bound := []byte(`const xq = path.join(env.HOME, "` + accountHelper + `")`)
	source = bytes.Replace(source, original, bound, 1)
	source = bytes.Replace(source, []byte("Installed to .opencode/plugins/xcodequeue.js."), []byte("Installed for this account."), 1)
	hint := []byte(`  if (response.decision === "block" && response.message) {
    response.message += ' If xq is missing from PATH, use "$HOME/` + accountHelper + `".'
  }
  return response
`)
	return bytes.Replace(source, result, hint, 1), nil
}

// Check the shared helper before enabling any new hook. Only unmodified assets
// recorded on an earlier installation can be replaced during an update.
// Configuration documents are merged separately and are never owned by xq.
func (u *account) prepare(root *os.Root, report *Report) error {
	record, ok, err := inspectDestination(root, accountRecord, report)
	if !ok {
		return err
	}
	u.record = record
	u.receipt = accountReceipt{Version: 1, Files: make(map[string]string)}
	if record.info != nil {
		var parsed accountReceipt
		decoder := json.NewDecoder(bytes.NewReader(record.content))
		decoder.DisallowUnknownFields()
		if !json.Valid(record.content) || decoder.Decode(&parsed) != nil || parsed.Version != 1 || parsed.Files == nil {
			report.conflict(accountRecord, "unrecognized XcodeQueue installation record", "Review the existing record before reinstalling.")
			return nil
		}
		u.receipt = parsed
	}
	data, err := os.ReadFile(u.executable)
	if err != nil {
		return fmt.Errorf("read the running xq executable: %w", err)
	}
	if len(data) == 0 {
		return errors.New("empty xq executable")
	}
	return installFile(root, accountHelper, filePlan{content: data, executable: true}, report, u)
}

func digest(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (u *account) installAsset(root *os.Root, name string, existing destination, file filePlan, report *Report) error {
	if name != accountHelper && (existing.info != nil || u.receipt.Files[name] != "") {
		u.hasAssets = true
	}
	mode := os.FileMode(0600)
	if file.executable {
		mode = 0700
	}
	if existing.info != nil {
		if (existing.info.Mode().Perm()&0100 != 0) != file.executable {
			report.conflict(name, "existing file has different executable permissions", "Review the file and its permissions before reinstalling.")
			return nil
		}
		if bytes.Equal(existing.content, file.content) {
			report.Unchanged = append(report.Unchanged, name)
			return nil
		}
		if u.receipt.Files[name] != digest(existing.content) {
			report.conflict(name, "existing file has custom content", "Review the file and move it aside if appropriate, then rerun xq install --global.")
			return nil
		}
	}
	count := len(report.Conflicts)
	if err := recordWrite(root, name, existing, file.content, mode, report); err != nil {
		return err
	}
	if len(report.Conflicts) == count {
		u.receipt.Files[name] = digest(file.content)
	}
	return nil
}

func (u *account) save(root *os.Root, report *Report) error {
	content, err := json.MarshalIndent(u.receipt, "", "  ")
	if err != nil {
		return err
	}
	content = append(content, '\n')
	if bytes.Equal(u.record.content, content) {
		report.Unchanged = append(report.Unchanged, accountRecord)
		return nil
	}
	return recordWrite(root, accountRecord, u.record, content, 0600, report)
}
