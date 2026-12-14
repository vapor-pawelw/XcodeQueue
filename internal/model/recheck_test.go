package model

import (
	"testing"
	"time"
)

func recheckExample() (QueueSnapshot, Job) {
	now := time.Unix(100, 0)
	exit := 0
	j := Job{
		ID: "original", Sequence: 1, Outcome: OutcomeSucceeded, ExitCode: &exit,
		AdmittedAt: now, StartedAt: &now, ExitedAt: &now, FinishedAt: &now,
		Diagnostic: &Diagnostic{Code: DiagEscapedProcesses},
	}
	b := &BuilderBlock{
		Token: "lease", Diagnostic: Diagnostic{Code: "process_unverified"}, Shared: true,
		Active: &ActiveLease{Token: "lease", JobID: j.ID, Journal: RecoveryJournal{
			SavedCheckout: &SavedCheckout{}, StageStarted: true,
			Process: &ProcessIdentity{PID: 20, GroupID: 20, StartID: "100.000000"},
		}},
	}
	return QueueSnapshot{Registration: Registration{Repository: Repository{ID: "repo"}},
		Slots: []BuilderSlot{{CheckoutVerified: true}, {Block: b}}}, j
}

func TestRecheckBindsAdmissionAndBlock(t *testing.T) {
	s, j := recheckExample()
	i, original := s.JobRecheck(j)
	if i != 1 || original == "" {
		t.Fatal("expected second slot to have a recheck token")
	}
	s.Paused = true
	if _, got := s.JobRecheck(j); got != original {
		t.Fatal("changing the pause flag invalidated the process evidence")
	}
	for name, modify := range map[string]func(*QueueSnapshot, *Job){
		"repository": func(s *QueueSnapshot, j *Job) { s.Registration.Repository.ID = "other" },
		"admission":  func(s *QueueSnapshot, j *Job) { j.AdmittedAt = j.AdmittedAt.Add(time.Nanosecond) },
		"slot":       func(s *QueueSnapshot, j *Job) { s.Slots[0], s.Slots[1] = s.Slots[1], s.Slots[0] },
		"block": func(s *QueueSnapshot, j *Job) {
			b := s.Slots[1].Block
			b.Token, b.Active.Token = "replacement", "replacement"
		},
	} {
		s, j := recheckExample()
		modify(&s, &j)
		if _, got := s.JobRecheck(j); got == original || got == "" {
			t.Errorf("%s change did not yield a distinct token", name)
		}
	}
}

func TestRecheckRequiresUnambiguousTerminalEvidence(t *testing.T) {
	for name, modify := range map[string]func(*QueueSnapshot, *Job){
		"maintenance":     func(s *QueueSnapshot, j *Job) { s.Maintenance = &MaintenanceLease{} },
		"active peer":     func(s *QueueSnapshot, j *Job) { s.Slots[0].Active = &ActiveLease{} },
		"duplicate block": func(s *QueueSnapshot, j *Job) { s.Slots[0] = s.Slots[1] },
		"other job":       func(s *QueueSnapshot, j *Job) { j.ID = "other" },
		"released":        func(s *QueueSnapshot, j *Job) { s.Slots[1].Block = nil },
		"restoration":     func(s *QueueSnapshot, j *Job) { s.Slots[1].Block.Diagnostic.Code = "restore_failed" },
		"wrong lease":     func(s *QueueSnapshot, j *Job) { s.Slots[1].Block.Active.Token = "other" },
		"pending launch":  func(s *QueueSnapshot, j *Job) { s.Slots[1].Block.Active.Journal.LaunchPending = true },
		"missing PID":     func(s *QueueSnapshot, j *Job) { s.Slots[1].Block.Active.Journal.Process = nil },
		"missing start":   func(s *QueueSnapshot, j *Job) { s.Slots[1].Block.Active.Journal.Process.StartID = "" },
		"no checkout":     func(s *QueueSnapshot, j *Job) { s.Slots[1].Block.Active.Journal.SavedCheckout = nil },
		"running":         func(s *QueueSnapshot, j *Job) { j.Phase = PhaseRunning },
		"failed":          func(s *QueueSnapshot, j *Job) { j.Outcome = OutcomeFailed },
		"timeout":         func(s *QueueSnapshot, j *Job) { j.Outcome = OutcomeTimedOut },
		"cancelled":       func(s *QueueSnapshot, j *Job) { j.Outcome = OutcomeCancelled },
		"late cancel":     func(s *QueueSnapshot, j *Job) { j.CancelRequestedAt = j.ExitedAt },
		"missing exit":    func(s *QueueSnapshot, j *Job) { j.ExitedAt = nil },
		"missing code":    func(s *QueueSnapshot, j *Job) { j.ExitCode = nil },
		"nonzero":         func(s *QueueSnapshot, j *Job) { *j.ExitCode = 1 },
		"unknown result":  func(s *QueueSnapshot, j *Job) { j.Diagnostic.Code = "process_inspection_failed" },
	} {
		s, j := recheckExample()
		modify(&s, &j)
		if i, token := s.JobRecheck(j); i != -1 || token != "" {
			t.Errorf("recheck offered after %s", name)
		}
	}
}

func TestFailedRecheckRequiresNormalExitAndProcessBlock(t *testing.T) {
	s, j := recheckExample()
	_, successful := s.JobRecheck(j)
	j.Outcome, *j.ExitCode = OutcomeFailed, 65
	if i, token := s.JobRecheck(j); i != 1 || token == "" || token == successful {
		t.Fatal("expected a distinct token for the completed build failure")
	}
	for name, modify := range map[string]func(*Job){
		"cancelled":        func(j *Job) { j.Outcome = OutcomeCancelled },
		"late cancel":      func(j *Job) { j.CancelRequestedAt = j.ExitedAt },
		"expired":          func(j *Job) { j.Outcome = OutcomeTimedOut },
		"signal":           func(j *Job) { j.ExitCode = nil },
		"no exit":          func(j *Job) { j.ExitedAt = nil },
		"invalid code":     func(j *Job) { *j.ExitCode = 256 },
		"invalid negative": func(j *Job) { *j.ExitCode = -1 },
		"interrupted":      func(j *Job) { j.Diagnostic.Code = DiagToolUnverified; *j.ExitCode = 8 },
		"other error":      func(j *Job) { j.Diagnostic.Code = "process_inspection_failed" },
	} {
		s, j := recheckExample()
		j.Outcome, *j.ExitCode = OutcomeFailed, 65
		modify(&j)
		if _, token := s.JobRecheck(j); token != "" {
			t.Errorf("%s unexpectedly permits a recheck", name)
		}
	}
}

func TestPostExitToolBlockRejectsInterruptedOrUnknownResult(t *testing.T) {
	s, j := recheckExample()
	// This is the diagnostic emitted by older workers when stopping a
	// leftover helper after a zero exit. It was also used for real stops.
	j.Diagnostic.Code = DiagToolUnverified
	if i, token := s.JobRecheck(j); i != 1 || token == "" {
		t.Fatal("successful client could not request an idle-server check")
	}
	for name, modify := range map[string]func(*Job){
		"cancelled despite zero exit": func(j *Job) { j.Outcome = OutcomeCancelled },
		"timeout despite zero exit":   func(j *Job) { j.Outcome = OutcomeTimedOut },
		"late cancel":                 func(j *Job) { j.CancelRequestedAt = j.ExitedAt },
		"interrupted":                 func(j *Job) { j.Outcome = OutcomeFailed; *j.ExitCode = 8 },
		"signal via wrapper":          func(j *Job) { j.Outcome = OutcomeFailed; *j.ExitCode = 143 },
		"mismatched outcome":          func(j *Job) { j.Outcome = OutcomeSucceeded; *j.ExitCode = 1 },
		"no observed exit":            func(j *Job) { j.ExitedAt = nil },
		"no result":                   func(j *Job) { j.ExitCode = nil },
		"no start":                    func(j *Job) { j.StartedAt = nil },
		"no finish":                   func(j *Job) { j.FinishedAt = nil },
	} {
		s, j := recheckExample()
		j.Diagnostic.Code = DiagToolUnverified
		modify(&j)
		if _, token := s.JobRecheck(j); token != "" || j.ClientExitWithSurvivors() {
			t.Errorf("%s could use the post-exit exception", name)
		}
	}
}

func TestDaemonVerificationIsIndependentOfOuterCommand(t *testing.T) {
	s, j := recheckExample()
	j.Outcome, *j.ExitCode = OutcomeFailed, 65
	j.Request.Argv = []string{"xcodebuild", "test"}
	tokens := make(map[string]bool)
	for _, diagnostic := range []string{DiagEscapedProcesses, DiagToolUnverified, DiagServerUnverified} {
		j.Diagnostic.Code = diagnostic
		slot, token := s.JobRecheck(j)
		if slot != 1 || token == "" || tokens[token] {
			t.Fatalf("no distinct recheck for %s", diagnostic)
		}
		tokens[token] = true
	}
	j.Diagnostic.Code = DiagToolUnverified
	for _, tc := range []struct {
		command []string
		code    int
		allow   bool
	}{
		{[]string{"/usr/bin/xcodebuild", "test"}, 65, true},
		{[]string{"/usr/bin/xcrun", "xcodebuild", "build"}, 65, true},
		{[]string{"xcrun", "other", "xcodebuild"}, 65, true},
		{[]string{"/bin/zsh", "-c", "xcodebuild test"}, 65, true},
		{[]string{"env", "CI=yes", "run"}, 1, true},
		{[]string{"./a-project-script"}, 42, true},
		{[]string{"bazel", "test"}, 3, true},
		{[]string{"bazel", "test"}, 8, false},
		{[]string{"./a-project-script"}, 128, false},
		{[]string{"xcodebuild"}, 8, false},
		{[]string{"xcodebuild"}, 130, false},
		{[]string{"xcodebuild"}, 0, false},
	} {
		j.Request.Argv, *j.ExitCode = tc.command, tc.code
		if _, token := s.JobRecheck(j); (token != "") != tc.allow {
			t.Errorf("unexpected eligibility for %q exit %d", tc.command, tc.code)
		}
	}
	j.Request.Argv, *j.ExitCode = []string{"xcodebuild", "test"}, 65
	for _, outcome := range []JobOutcome{OutcomeCancelled, OutcomeTimedOut, OutcomeSucceeded} {
		j.Outcome = outcome
		if _, token := s.JobRecheck(j); token != "" {
			t.Fatalf("recheck offered after %s", outcome)
		}
	}
	j.Outcome, j.CancelRequestedAt = OutcomeFailed, j.ExitedAt
	if _, token := s.JobRecheck(j); token != "" {
		t.Fatal("late cancellation permitted a daemon recheck")
	}
}
