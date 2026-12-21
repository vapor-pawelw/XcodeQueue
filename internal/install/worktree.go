package install

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

// WorktreeFiles lists just the project-specific changes. A missing token means
// the user must review the files separately. No hook or skill text is exported.
type WorktreeFiles struct {
	Paths        []string `json:"paths,omitempty"`
	Config       string   `json:"config,omitempty"`
	Detail       string   `json:"detail,omitempty"`
	PreviewToken string   `json:"preview_token,omitempty"`
}

type migration struct {
	WorktreeFiles
	fingerprint string
	originals   map[string]destination
	configAfter []byte
	hookGroup   []byte
}

// Removing a duplicate authorizes a read-only check of the account files.
// Enabling or repairing the account integration requires a different review.
func (m *migration) token(install bool) string {
	if install {
		return digest([]byte("install\x00" + m.fingerprint))
	}
	return digest([]byte("verify\x00" + m.fingerprint))
}

// Older xq versions did not write project receipts. Recognize only the exact
// shipped bytes of superseded files, at the matching manifest destination.
func shippedProjectFile(name string, data, current []byte) bool {
	if bytes.Equal(data, current) {
		return true
	}
	switch {
	case name == ".opencode/plugins/xcodequeue.js":
		return digest(data) == "957aa70a9c4fcab32fe9fe950b61a5f1c52aab3cf18aa6dc2430fc72fa4dbfe7" // 4b3ca94
	case strings.HasSuffix(name, "/skills/xcodequeue/SKILL.md"):
		switch digest(data) {
		case "3a0e465a4bf00995e8fbbab34f2f90fbb6917e7e15b12c8c8db2f0cf566668bb", // 1b082ad
			"86f1acd186fb945d1688bc9c3f49d787d41919544598fe712d0086035bf8ced0", // 6841c41
			"4ba3e6b9691e1e8172d24a0f29eb6660224edfe1142d6c631b8fcb359bb314ae", // c80c697
			"6b8df16c91d8c93fb2c86e710a22bd1e5dfe3563991c4679a5bd092822da8259", // c5c628d
			"64d9cea74cd8fe71a9dd5f0037600c50c8e671dbdd8cd355d0d71f2aaba2f156", // 5e87a25
			"1e8197a42cdbf5bb0b85fcb4b3c328be99a4256f65e6f537b52345a5c5de6ae8", // 08d3427
			"d06f3453b97d5573b73c12b20a91a3453748240752036a257d020df477c97c33", // fecfd94
			"60ffaf5996dbdab6f2888f5e88c7b408279f9ec48b00777f9498201c8cac70d7", // 90d505f
			"a562116d29ab3b4b7153857e814b8433d2c14893d814777172c28ea52b4d674d", // 3ac5a26
			"ea335283437fec74253efcc9c6f7e46992058e3bc914ff73b314fd8d367acc2d", // 44492de
			"056d8b5f457354fb7766703108f1d429fed21439998b878676f612b82aa14034", // e8fc5c2
			"e0ca0873f2c2366e1ceaa44dc112e453f352be7257d38f50f84afeac8dce2bfa", // 9cf4d1b
			"f879e88abf703b7842e0c7702a85240e20ce457eafb7abffa9bee0a230a39aec", // aa9db1f
			"d17690afb822ca3cbe1da54b5229461231e83f31ad66db90caad8ed10790224e", // 44edbcc
			"9b12b4bcfef323d0973b50f744b8634432a66357583cdc8bcf6f0fb57795c8ea", // e100c9f
			"669f73ab78faa4b3d323bc7a257898fa7145022396d4757668d5d8c189568a60": // a7dbd48
			return true
		}
	}
	return false
}

// InspectWorktree augments an account report for only the selected Git root.
// Git metadata, project files and agent settings all remain untouched.
func (i Installer) InspectWorktree(home string, loc model.Location, status *AccountStatus) error {
	root, err := os.OpenRoot(loc.Worktree)
	if err != nil {
		return err
	}
	defer root.Close()
	status.WorktreeRoot = loc.Worktree
	for index := range status.Clients {
		client := &status.Clients[index]
		m, err := i.projectPlan(home, loc, root, client.Target)
		if err != nil {
			client.Worktree = &WorktreeFiles{Detail: err.Error()}
			continue
		}
		if m == nil {
			continue
		}
		switch client.State {
		case "installed":
			m.PreviewToken = m.token(false)
		case "missing", "update":
			m.PreviewToken = m.token(true)
		default:
			m.Detail = "Resolve the account integration issue before moving the worktree files."
		}
		client.Worktree = &m.WorktreeFiles
	}
	return nil
}

const projectFileLimit = 4 << 20

func (i Installer) projectPlan(home string, loc model.Location, root *os.Root, target model.InstallTarget) (*migration, error) {
	p, err := i.plan(string(target), &Report{}, nil)
	if err != nil {
		return nil, err
	}
	m := &migration{originals: make(map[string]destination)}
	for _, name := range sortedKeys(p.files) {
		file, err := readLimitedDestination(root, name, projectFileLimit)
		if err != nil {
			return nil, err
		}
		if file.info == nil {
			continue
		}
		if !shippedProjectFile(name, file.content, p.files[name].content) {
			return nil, fmt.Errorf("%s has custom content. Review it manually", name)
		}
		m.Paths = append(m.Paths, name)
		m.originals[name] = file
	}
	for name, cfg := range p.configs {
		file, err := readLimitedDestination(root, name, projectFileLimit)
		if err != nil {
			return nil, err
		}
		if file.info == nil {
			continue
		}
		if cfg.format != model.ConfigJSON || len(cfg.edits) != 1 {
			return nil, fmt.Errorf("review %s manually", name)
		}
		m.configAfter, m.hookGroup, err = withoutProjectHook(file.content, cfg.edits[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if m.configAfter != nil {
			m.Config = name
			m.originals[name] = file
		}
	}
	if len(m.originals) == 0 {
		return nil, nil
	}

	// Bind approval to the exact checkout, client, destinations and file
	// versions shown on Review. Other clients can share the account helper.
	user := &account{home: filepath.Clean(home)}
	accountPlan, err := i.plan(string(target), &Report{}, user)
	if err != nil {
		return nil, err
	}
	accountRoot, err := filepath.EvalSymlinks(user.home)
	if err != nil {
		return nil, err
	}
	projectRoot, err := filepath.EvalSymlinks(loc.Worktree)
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.New()
	fmt.Fprintf(fingerprint, "xq-migrate-v1\x00%s\x00%s\x00%s\x00%s\x00", target, accountRoot, projectRoot, loc.Repository.GitCommonDir)
	destinations := append(sortedKeys(accountPlan.files), sortedKeys(accountPlan.configs)...)
	for _, name := range append(destinations, accountHelper, accountRecord) {
		dest := filepath.Join(accountRoot, name)
		if rel, err := filepath.Rel(projectRoot, dest); err == nil && filepath.IsLocal(rel) {
			return nil, errors.New("account files would be installed inside this worktree")
		}
		fmt.Fprintf(fingerprint, "%s\x00", name)
	}
	for _, name := range append([]string{".", ".git"}, sortedKeys(m.originals)...) {
		info := m.originals[name].info
		if info == nil {
			info, err = root.Lstat(name)
			if err != nil {
				return nil, err
			}
		}
		id, err := fileid.Of(info)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(fingerprint, "%s\x00%d:%d:%d:%s\x00", name, id.Device, id.Inode, info.Mode(), digest(m.originals[name].content))
	}
	m.fingerprint = string(fingerprint.Sum(nil))
	return m, nil
}

// Remove just the exact matcher group. A modified timeout, a second copy, or
// a user combining hooks in one group all require manual review.
func withoutProjectHook(data []byte, edit configEdit) (after, group []byte, err error) {
	doc, err := parseJSON(data)
	if err != nil {
		return nil, nil, errors.New("invalid hook settings. Review this file manually")
	}
	// A user may have reused the installed script for another event. Such a
	// reference must be reviewed before its target can be removed.
	if hooks := doc.fields["hooks"]; hooks != nil {
		for event, groups := range hooks.fields {
			if event != "PreToolUse" && referencesXQHook(groups.value) {
				return nil, nil, errors.New("another event uses the XcodeQueue hook. Review this file manually")
			}
		}
	}
	node := doc
	for _, key := range edit.key {
		if _, ok := node.value.(map[string]any); !ok {
			return nil, nil, errors.New("unexpected hook settings. Review this file manually")
		}
		node = node.fields[key]
		if node == nil {
			return nil, nil, nil
		}
	}
	entries, ok := node.value.([]any)
	if !ok {
		return nil, nil, errors.New("expected a list of PreToolUse hooks")
	}
	found := -1
	for j, entry := range entries {
		if valuesEqual(entry, edit.value) && found < 0 {
			found = j
			continue
		}
		if referencesXQHook(entry) {
			return nil, nil, errors.New("custom or duplicate XcodeQueue hook. Review this file manually")
		}
	}
	if found < 0 {
		return nil, nil, nil
	}
	start, end := node.bounds[found], node.bounds[found+1]
	group = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data[start:end]), []byte(",")))
	// For non-first elements the preceding comma is inside [start,end).
	if found == 0 && len(entries) > 1 {
		end += bytes.IndexByte(data[end:node.bounds[2]], ',') + 1
	}
	after = append(bytes.Clone(data[:start]), data[end:]...)
	if !json.Valid(after) || !json.Valid(group) {
		return nil, nil, errors.New("could not isolate the project hook")
	}
	return after, group, nil
}

func referencesXQHook(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		command, _ := v["command"].(string)
		return strings.Contains(command, "xcodequeue-pre-command") ||
			strings.Contains(command, accountHelper) ||
			strings.Contains(command, "xq hook ") || referencesXQHook(v["hooks"])
	case []any:
		for _, entry := range v {
			if referencesXQHook(entry) {
				return true
			}
		}
	}
	return false
}
