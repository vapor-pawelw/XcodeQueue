package install

import (
	"fmt"
	"path/filepath"

	"xcodequeue/internal/model"
)

// AccountStatus reports the files that the selected xq would install. Only
// the agent can say whether it has loaded or trusted them.
type AccountStatus struct {
	SchemaVersion int           `json:"schema_version"`
	Helper        string        `json:"helper"`
	Clients       []ClientFiles `json:"clients"`
	WorktreeRoot  string        `json:"worktree_root,omitempty"`
}

type ClientFiles struct {
	Target   model.InstallTarget `json:"target"`
	State    string              `json:"state"`
	Paths    []string            `json:"paths,omitempty"`
	Detail   string              `json:"detail,omitempty"`
	Worktree *WorktreeFiles      `json:"worktree,omitempty"`
}

// InspectGlobal uses the same file comparisons and config merge checks as a
// real install. Preview mode never creates files, including locks or receipts.
func (i Installer) InspectGlobal(home, executable string) AccountStatus {
	status := AccountStatus{SchemaVersion: 1, Helper: "~/" + accountHelper}
	for _, target := range []model.InstallTarget{model.InstallClaude, model.InstallCodex, model.InstallOpenCode} {
		user := &account{home: filepath.Clean(home), executable: executable, preview: true}
		client := ClientFiles{Target: target, State: "unavailable"}
		manifest, err := user.manifest(target)
		if err == nil {
			client.Paths = []string{"~/" + manifest.SkillDestination}
			for _, file := range manifest.Files {
				client.Paths = append(client.Paths, "~/"+file.Destination)
			}
			for _, edit := range manifest.ConfigEdits {
				client.Paths = append(client.Paths, "~/"+edit.Path)
			}
			var report Report
			report, err = i.install(user.home, string(target), user)
			switch {
			case err != nil:
			case len(report.Conflicts) != 0:
				client.State = "conflict"
				conflict := report.Conflicts[0]
				client.Detail = fmt.Sprintf("~/%s: %s", conflict.Path, conflict.Reason)
			case len(report.Changed) == 0:
				client.State = "installed"
			case user.hasAssets:
				client.State = "update"
			default:
				client.State = "missing"
			}
		}
		if err != nil {
			client.Detail = err.Error()
		}
		status.Clients = append(status.Clients, client)
	}
	return status
}
