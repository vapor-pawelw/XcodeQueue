package model

import "encoding/json"

const InstallManifestSchemaVersion = 1

// AccountHelper is relative to HOME. The installer and the command classifier
// agree on this path even when the shell has no Terminal installation.
const AccountHelper = ".local/share/xcodequeue/agents/xq"

type InstallTarget string

const (
	InstallClaude   InstallTarget = "claude"
	InstallCodex    InstallTarget = "codex"
	InstallOpenCode InstallTarget = "opencode"
)

// InstallManifest describes one client's project-local installation. Source
// paths address the assets embedded with xq and destinations address the repo.
type InstallManifest struct {
	SchemaVersion    int             `json:"schema_version"`
	Target           InstallTarget   `json:"target"`
	SkillDestination string          `json:"skill_destination"`
	Files            []InstallFile   `json:"files,omitempty"`
	ConfigEdits      []InstallConfig `json:"config_edits,omitempty"`
	TrustStep        string          `json:"trust_step,omitempty"`
}

type InstallFile struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Executable  bool   `json:"executable,omitempty"`
}

type ConfigFormat string

const (
	ConfigJSON  ConfigFormat = "json"
	ConfigJSONC ConfigFormat = "jsonc"
	ConfigTOML  ConfigFormat = "toml"
)

type ConfigAction string

const (
	ConfigSet    ConfigAction = "set"
	ConfigAppend ConfigAction = "append"
)

// InstallConfig declares one change in a structured configuration document.
type InstallConfig struct {
	Path   string          `json:"path"`
	Format ConfigFormat    `json:"format"`
	Key    []string        `json:"key"`
	Action ConfigAction    `json:"action"`
	Value  json.RawMessage `json:"value"`
	Match  []string        `json:"match,omitempty"`
}
