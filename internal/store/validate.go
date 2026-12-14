package store

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"xcodequeue/internal/model"
)

// validateState checks the invariants every committed revision satisfies.
// A failure on load means the file was damaged or hand-edited.
func validateState(st *state) error {
	s := &st.snap
	if err := validateRegistration(s.Registration); err != nil {
		return corrupt("registration: %v", err)
	}

	ids := make(map[string]*model.Job, len(s.Jobs))
	requests := make(map[string]string)
	var lastSeq uint64
	claimed := make(map[string]bool)
	for i := range s.Jobs {
		j := &s.Jobs[i]
		if err := validJobID(j.ID); err != nil {
			return corrupt("job %d: %v", i, err)
		}
		if ids[j.ID] != nil {
			return corrupt("job %s appears more than once", j.ID)
		}
		ids[j.ID] = j
		if j.Sequence == 0 || j.Sequence <= lastSeq {
			return corrupt("job %s: sequence %d is not in ascending admission order", j.ID, j.Sequence)
		}
		if j.Sequence >= st.nextSequence {
			return corrupt("job %s: sequence %d is not below next_sequence %d", j.ID, j.Sequence, st.nextSequence)
		}
		lastSeq = j.Sequence
		if err := validateRequest(j.Request); err != nil {
			return corrupt("job %s: %v", j.ID, err)
		}
		if j.Request.Isolated && !st.pool {
			return corrupt("job %s requests isolation without a builder pool", j.ID)
		}
		if rid := j.Request.RequestID; rid != "" {
			if other, ok := requests[rid]; ok {
				return corrupt("jobs %s and %s share request ID %q", other, j.ID, rid)
			}
			requests[rid] = j.ID
		}
		if j.AdmittedAt.IsZero() {
			return corrupt("job %s has no admission time", j.ID)
		}
		switch {
		case j.Phase == "" && j.Outcome == "":
			return corrupt("job %s has neither a phase nor an outcome", j.ID)
		case j.Phase != "" && j.Outcome != "":
			return corrupt("job %s has both a phase and an outcome", j.ID)
		case j.Outcome != "":
			if !validOutcome(j.Outcome) {
				return corrupt("job %s has unknown outcome %q", j.ID, j.Outcome)
			}
			if j.FinishedAt == nil {
				return corrupt("job %s is terminal without a finish time", j.ID)
			}
		default:
			if phaseRank(j.Phase) < 0 {
				return corrupt("job %s has unknown phase %q", j.ID, j.Phase)
			}
			if j.Phase != model.PhaseQueued {
				claimed[j.ID] = true
			}
		}
		if err := validateDiagnostics(j); err != nil {
			return corrupt("job %s: %v", j.ID, err)
		}
	}
	if st.nextSequence == 0 {
		return corrupt("next_sequence must be positive")
	}

	if st.pool {
		if len(s.Slots) != model.PoolSize || s.Registration.Builder.Mode != model.BuilderDedicated {
			return corrupt("pool state requires exactly %d dedicated slots", model.PoolSize)
		}
	} else if len(s.Slots) != 1 {
		return corrupt("single-builder state requires one slot")
	}

	tokens := make(map[string]bool)
	recordToken := func(token string) bool {
		if token == "" || tokens[token] {
			return false
		}
		tokens[token] = true
		return true
	}
	if m := s.Maintenance; m != nil {
		if !recordToken(m.Token) || (st.pool && m.PoolSetupLock.Inode != 0) {
			return corrupt("the maintenance lease has invalid token or setup evidence")
		}
	}
	active, exclusive := 0, false
	blockedJobs := make(map[string]bool)
	gitDirs := make(map[string]bool)
	for _, slot := range s.Slots {
		if st.pool {
			id := slot.Identity
			if !filepath.IsAbs(id.GitDir) || id.Root.Inode == 0 || id.Admin.Inode == 0 ||
				id.Lock.Inode == 0 || gitDirs[id.GitDir] {
				return corrupt("each pool slot requires a distinct registered worktree and checkout lock")
			}
			gitDirs[id.GitDir] = true
		}
		if a := slot.Active; a != nil {
			if !recordToken(a.Token) || !claimed[a.JobID] {
				return corrupt("the active lease has a missing or duplicate token or job (%q)", a.JobID)
			}
			delete(claimed, a.JobID)
			active++
			exclusive = exclusive || !ids[a.JobID].Request.Isolated
			if err := validateJournal(a.Journal); err != nil {
				return corrupt("active journal: %v", err)
			}
		}
		if b := slot.Block; b != nil {
			if !recordToken(b.Token) || b.Diagnostic.Code == "" || (b.Active != nil && b.Maintenance != nil) {
				return corrupt("the builder block needs a unique token, a diagnostic and at most one lease")
			}
			if a := b.Active; a != nil {
				job := ids[a.JobID]
				if a.Token != b.Token || job == nil || job.Outcome == "" || blockedJobs[a.JobID] {
					return corrupt("the builder block must retain its own terminal job")
				}
				blockedJobs[a.JobID] = true
				if st.pool && !b.Shared && (!job.Request.Isolated ||
					(!a.Journal.ProcessStopped && (a.Journal.LaunchPending || a.Journal.Process != nil))) {
					return corrupt("a quiescence block must hold the whole pool")
				}
				if err := validateJournal(a.Journal); err != nil {
					return corrupt("block journal: %v", err)
				}
			}
			if m := b.Maintenance; m != nil && (m.Token != b.Token || (st.pool && !b.Shared)) {
				return corrupt("the builder block has invalid maintenance evidence")
			}
		}
		if slot.Active != nil && slot.Block != nil || slot.CheckoutVerified != (slot.Active == nil && slot.Block == nil) {
			return corrupt("builder checkout verification conflicts with slot ownership")
		}
		if s.Maintenance != nil && !slot.CheckoutVerified {
			return corrupt("maintenance overlaps an owned or blocked slot")
		}
	}
	if len(claimed) != 0 {
		return corrupt("jobs %v are claimed without an active lease", claimed)
	}
	if active > 1 && exclusive {
		return corrupt("an exclusive job overlaps another builder lease")
	}
	return nil
}

func validateRegistration(r model.Registration) error {
	if r.Repository.ID == "" {
		return fmt.Errorf("repository ID is empty")
	}
	switch r.Builder.Mode {
	case model.BuilderDedicated, model.BuilderMain:
	default:
		return fmt.Errorf("unknown builder mode %q", r.Builder.Mode)
	}
	if !filepath.IsAbs(r.Builder.Path) {
		return fmt.Errorf("builder path %q is not absolute", r.Builder.Path)
	}
	return nil
}

func validateRequest(r model.JobRequest) error {
	if err := r.Labels.Validate(); err != nil {
		return err
	}
	switch r.SourceMode {
	case "", model.SourceSnapshot:
	default:
		return fmt.Errorf("unknown source mode %q", r.SourceMode)
	}
	if len(r.Argv) == 0 || r.Argv[0] == "" {
		return fmt.Errorf("argv must name a program")
	}
	src := r.Source
	if !filepath.IsAbs(src.Worktree) {
		return fmt.Errorf("source worktree %q is not absolute", src.Worktree)
	}
	wd := src.WorkingDir
	if wd == "" || path.IsAbs(wd) || path.Clean(wd) != wd || wd == ".." || strings.HasPrefix(wd, "../") {
		return fmt.Errorf("source working directory %q is not a clean relative path", wd)
	}
	if !isObjectID(src.Commit) {
		return fmt.Errorf("source commit %q is not a full object ID", src.Commit)
	}
	if r.WaitTimeout < 0 || r.RunTimeout < 0 {
		return fmt.Errorf("timeouts cannot be negative")
	}
	return nil
}

func validateJournal(j model.RecoveryJournal) error {
	if c := j.SavedCheckout; c != nil {
		if !isObjectID(c.Commit) {
			return fmt.Errorf("saved checkout commit %q is not a full object ID", c.Commit)
		}
		if c.BranchRef != "" && !strings.HasPrefix(c.BranchRef, "refs/heads/") {
			return fmt.Errorf("saved branch %q is not a refs/heads/ name", c.BranchRef)
		}
	}
	if j.StageStarted && j.SavedCheckout == nil {
		return fmt.Errorf("staging intent requires the saved checkout")
	}
	if p := j.Process; p != nil && p.PID <= 0 {
		return fmt.Errorf("process identity has invalid PID %d", p.PID)
	}
	return nil
}

func validateDiagnostics(j *model.Job) error {
	if j.Diagnostic != nil && j.Diagnostic.Code == "" {
		return fmt.Errorf("diagnostic has no code")
	}
	for _, a := range j.AssetDiagnostics {
		if a.Code == "" || a.Path == "" {
			return fmt.Errorf("asset diagnostic needs a path and code")
		}
	}
	return nil
}

// validJobID accepts IDs that are safe in a ref name component and a file name.
func validJobID(id string) error {
	if id == "" || len(id) > 128 {
		return fmt.Errorf("job ID must have 1 to 128 characters")
	}
	for i, r := range id {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			(i > 0 && (r == '-' || r == '_' || r == '.'))
		if !ok {
			return fmt.Errorf("job ID %q must use letters, digits, '-', '_' or '.', starting with a letter or digit", id)
		}
	}
	if strings.Contains(id, "..") || strings.HasSuffix(id, ".") || strings.HasSuffix(id, ".lock") {
		return fmt.Errorf("job ID %q is not a valid ref component", id)
	}
	return nil
}

func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func validOutcome(o model.JobOutcome) bool {
	switch o {
	case model.OutcomeSucceeded, model.OutcomeFailed, model.OutcomeCancelled, model.OutcomeTimedOut:
		return true
	}
	return false
}

// phaseRank orders nonterminal phases. Active phases only move forward.
func phaseRank(p model.JobPhase) int {
	switch p {
	case model.PhaseQueued:
		return 0
	case model.PhaseStaging:
		return 1
	case model.PhaseCheckingAssets:
		return 2
	case model.PhaseRunning:
		return 3
	case model.PhaseStopping:
		return 4
	case model.PhaseRestoring:
		return 5
	}
	return -1
}
