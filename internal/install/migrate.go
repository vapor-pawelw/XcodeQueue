package install

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"xcodequeue/internal/model"
)

var errStaleMigration = errors.New("integration files or worktree changed. Review xq agents --worktree again")

// MigrateWorktree is an explicit, per-client operation. An ordinary account
// install never retires project files, including on upgrade. Serialize with
// installers in both locations, always taking the home lock first.
func (i Installer) MigrateWorktree(home, executable string, loc model.Location, target model.InstallTarget, token string) (Report, error) {
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" || !filepath.IsAbs(executable) ||
		!filepath.IsAbs(loc.Worktree) || token == "" || target == "all" {
		return Report{}, errors.New("worktree migration requires one client and a reviewed installation plan")
	}
	user, err := os.OpenRoot(home)
	if err != nil {
		return Report{}, err
	}
	defer user.Close()
	accountLock, err := lockInstallRoot(user)
	if err != nil {
		return Report{}, err
	}
	defer accountLock.Close()
	root, err := os.OpenRoot(loc.Worktree)
	if err != nil {
		return Report{}, err
	}
	defer root.Close()
	a, err := user.Stat(".")
	if err != nil {
		return Report{}, err
	}
	b, err := root.Stat(".")
	if err != nil {
		return Report{}, err
	}
	if os.SameFile(a, b) {
		return Report{}, errors.New("account and worktree directories must be separate")
	}
	projectLock, err := lockInstallRoot(root)
	if err != nil {
		return Report{}, err
	}
	defer projectLock.Close()

	reviewed := func() (*migration, error) {
		m, err := i.projectPlan(home, loc, root, target)
		if err != nil {
			return nil, fmt.Errorf("%w. %v", errStaleMigration, err)
		}
		if m == nil || (m.token(false) != token && m.token(true) != token) ||
			!sameDirectory(home, a) || !sameDirectory(loc.Worktree, b) {
			return nil, errStaleMigration
		}
		return m, nil
	}
	m, err := reviewed()
	if err != nil {
		return Report{}, err
	}
	// Preflight without enabling a second hook if we already know one of the
	// account files conflicts. Verify the installed files before retiring any
	// project hook, even when the user already had an account installation.
	install := func(preview bool) (Report, error) {
		return i.installLocked(user, string(target), &account{home: filepath.Clean(home), executable: executable, preview: preview})
	}
	preview, err := install(true)
	if err != nil || len(preview.Conflicts) != 0 {
		preview.Changed = nil
		return preview, err
	}
	if len(preview.Changed) != 0 && token != m.token(true) {
		return Report{}, errStaleMigration
	}
	// If we cannot save the project copy, do not enable a second hook.
	// Recheck the plan both after the backup and after account installation.
	var saved Report
	if err := m.archive(user, target, &saved); err != nil {
		return saved, fmt.Errorf("could not back up the integration. Worktree files were preserved: %w", err)
	}
	if _, err := reviewed(); err != nil {
		return saved, err
	}
	report := preview
	if len(preview.Changed) != 0 {
		report, err = install(false)
	}
	report.preview = false
	report.Backup = saved.Backup
	if err != nil || len(report.Conflicts) != 0 {
		return report, err
	}
	check, err := install(true)
	if err != nil {
		return report, err
	}
	if len(check.Conflicts) != 0 || len(check.Changed) != 0 {
		return report, errors.New("could not verify the account installation. Worktree files were preserved")
	}
	if _, err := reviewed(); err != nil {
		return report, err
	}
	// Disable any explicit reference first. A partial failure must never leave
	// a client trying to execute a script this migration just removed.
	if m.Config != "" {
		before := m.originals[m.Config]
		if err := writeDestination(root, m.Config, before, m.configAfter, before.info.Mode().Perm()); err != nil {
			return report, fmt.Errorf("update %s: %w", m.Config, err)
		}
		report.Edited = append(report.Edited, m.Config)
	}
	for _, name := range m.Paths {
		before := m.originals[name]
		current, err := readLimitedDestination(root, name, projectFileLimit)
		if err != nil || current.info == nil || !os.SameFile(before.info, current.info) ||
			before.info.Mode() != current.info.Mode() || !bytes.Equal(before.content, current.content) ||
			!sameDirectory(loc.Worktree, b) {
			return report, errStaleMigration
		}
		if err := root.Remove(name); err != nil {
			return report, fmt.Errorf("remove %s: %w", name, err)
		}
		report.Archived = append(report.Archived, name)
	}
	return report, nil
}

func sameDirectory(name string, expected os.FileInfo) bool {
	actual, err := os.Stat(name)
	return err == nil && os.SameFile(expected, actual)
}

// Keep only the original XcodeQueue files and matching hook group. Unrelated
// client settings never leave the project. Backups are outside discovery paths.
func (m *migration) archive(home *os.Root, target model.InstallTarget, report *Report) error {
	parent := path.Join(path.Dir(accountRecord), "backups")
	dir := path.Join(parent, string(target)+"-"+rand.Text())
	if _, err := readDestination(home, dir); err != nil {
		return err
	}
	if err := home.MkdirAll(parent, 0700); err != nil {
		return err
	}
	if err := home.Mkdir(dir, 0700); err != nil {
		return err
	}
	for _, name := range m.Paths {
		file := m.originals[name]
		if err := writeDestination(home, path.Join(dir, name), destination{}, file.content, 0600|file.info.Mode().Perm()&0100); err != nil {
			return err
		}
	}
	if m.Config != "" {
		if err := writeDestination(home, path.Join(dir, "PreToolUse.json"), destination{}, m.hookGroup, 0600); err != nil {
			return err
		}
	}
	report.Backup = "~/" + dir
	return nil
}
