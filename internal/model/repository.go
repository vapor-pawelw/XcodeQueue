// Package model defines data exchanged between XcodeQueue components.
package model

import (
	"path/filepath"
	"strconv"
)

type BuilderMode string

const (
	BuilderDedicated BuilderMode = "dedicated"
	BuilderMain      BuilderMode = "main_worktree"
	BuilderPool      BuilderMode = "dedicated_pool" // Public status mode for two dedicated slots.
)

type BuilderHealth string

const (
	BuilderHealthy  BuilderHealth = "healthy"
	BuilderBlocked  BuilderHealth = "blocked"
	BuilderDegraded BuilderHealth = "degraded"
)

// Repository identifies a queue by its canonical Git common directory.
type Repository struct {
	ID           string
	GitCommonDir string
	MainWorktree string
	StateDir     string
}

// Location adds the caller's worktree and directory to the repository identity.
type Location struct {
	Repository Repository
	Worktree   string
	WorkingDir string // Slash-separated path relative to Worktree, "." at its root.
}

type FileIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type WorktreeIdentity struct {
	GitDir string       `json:"git_dir"`
	Admin  FileIdentity `json:"admin"`
	Root   FileIdentity `json:"root"`
	Lock   FileIdentity `json:"checkout_lock"`
	// Only the primary registration records this inode. Pool state keeps
	// its existing format and checks the registered common directory path.
	Common FileIdentity `json:"common,omitzero"`
}

type Builder struct {
	Mode BuilderMode
	Path string
	// These are supplied for checkout operations, separately from the
	// path and mode in the queue's registration.
	GitCommonDir string
	MutationLock string
	Identity     WorktreeIdentity
}

type Registration struct {
	Repository Repository
	Builder    Builder
}

const PoolSize = 2

func SlotID(index int) string {
	return "slot-" + strconv.Itoa(index+1)
}

func (r Registration) PoolBuilder(index int) Builder {
	b := r.Builder
	if index != 0 {
		b.Path += "-" + strconv.Itoa(index+1)
	}
	b.GitCommonDir = r.Repository.GitCommonDir
	b.MutationLock = filepath.Join(r.Repository.StateDir, SlotID(index)+".checkout.lock")
	return b
}

func (r Registration) SlotOutputDir(index int) string {
	return filepath.Join(r.Repository.StateDir, "cleanup-outputs", SlotID(index))
}

// BazelOutputBase is a stable path a wrapper may select explicitly. Keep
// warm servers and caches outside the inventory of disposable build outputs.
func (r Registration) BazelOutputBase(index int) string {
	return filepath.Join(r.Repository.StateDir, "bazel", SlotID(index))
}

// Source is the immutable input selected from the submitting worktree.
type Source struct {
	Worktree   string
	WorkingDir string // Slash-separated path relative to Worktree, "." at its root.
	Commit     string // Full Git object ID, for either supported Git object format.
	Branch     string // Short branch name, empty for a detached HEAD.
}

// SourceSelection includes submission feedback that does not affect a retry's identity.
type SourceSelection struct {
	Source      Source
	HasExcluded bool // Source selection omitted pending changes or unselected untracked files.
}

// SavedCheckout is the restore point observed before staging.
type SavedCheckout struct {
	Commit    string // Full object ID, including when BranchRef is set.
	BranchRef string // Full refs/heads/... name, empty for a detached checkout.
}
