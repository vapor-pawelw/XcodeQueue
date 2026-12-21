package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestDoctorBazelUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--bazel"}, {"--bazel", ""}, {"--bazel", "--json"},
		{"--bazel", "job-6", "--bazel", "job-6"},
		{"--bazel-output-base", "/base"}, {"--bazel-search-root", "/cache"},
		{"--bazel", "job-6", "--bazel-search-root", "relative"},
		{"--bazel", "job-6", "--bazel-search-root", "/"},
		{"--bazel", "job-6", "--bazel-output-base", "/a", "--bazel-search-root", "/b"},
		{"--bazel", "job-6", "--bazel-search-root", "/a", "--bazel-search-root", "/b"},
		{"--bazel", "job-6", "--bazel-search-root", "/a", "--probe-idle"},
		{"--bazel", "job-6", "--bazel-output-base", "relative"},
		{"--bazel", "job-6", "--bazel-output-base", "/"},
		{"--bazel", "job-6", "--bazel-output-base", "/one", "--bazel-output-base", "/two"},
		{"--bazel", "job-6", "--if-block", "token"},
		{"--probe-idle"}, {"--probe-idle", "--json"},
		{"--probe-idle", "--bazel", "job-6", "--bazel-output-base", "/base"},
		{"--bazel", "job-6", "--probe-idle", "--probe-idle"},
		{"--bazel", "job-6", "--probe-idle=false"},
		{"--bazel", "job-6", "job-7"},
	} {
		if got := invoke(t.Context(), &CLI{}, ".", append([]string{"doctor"}, args...)...); got.code != 2 || got.stdout != "" {
			t.Errorf("doctor %v: %+v", args, got)
		}
	}
}

// Neither ordinary snapshots nor worker actions should be reached here.
type diagnosticStore struct {
	ports.Store
	snapshot model.QueueSnapshot
}

func (s *diagnosticStore) DiagnosticSnapshot(context.Context) (model.QueueSnapshot, error) {
	return s.snapshot, nil
}

type diagnosticWorker struct {
	ports.Worker
	onObserve func()
}

func (w *diagnosticWorker) DiagnoseBazel(_ context.Context, _ model.QueueSnapshot, job model.Job, opts ports.BazelDiagnosticOptions) (ports.BazelReport, error) {
	w.onObserve()
	r := ports.BazelReport{SchemaVersion: 1, Job: model.JobReference(job.Sequence), Observation: "live_records_match"}
	if opts.ProbeIdle {
		r.IdleProbe = "command_result"
	}
	return r, nil
}

func blockedBazelFixture() (*CLI, *diagnosticStore, *diagnosticWorker) {
	now := time.Unix(100, 0)
	exit := 0
	job := model.Job{
		ID: "private-internal-id", Sequence: 6, Outcome: model.OutcomeSucceeded, ExitCode: &exit,
		AdmittedAt: now, StartedAt: &now, ExitedAt: &now, FinishedAt: &now,
		Diagnostic: &model.Diagnostic{Code: model.DiagEscapedProcesses, Message: "private message"},
	}
	block := &model.BuilderBlock{
		Token: "private-lease", Diagnostic: model.Diagnostic{Code: "process_unverified"}, Shared: true,
		Active: &model.ActiveLease{Token: "private-lease", JobID: job.ID, Journal: model.RecoveryJournal{
			SavedCheckout: &model.SavedCheckout{}, StageStarted: true,
			Process: &model.ProcessIdentity{PID: 20, GroupID: 20, StartID: "100.000000"},
		}},
	}
	reg := model.Registration{Repository: model.Repository{ID: "private-repo", StateDir: "/private/queue"}}
	s := &diagnosticStore{snapshot: model.QueueSnapshot{Registration: reg, Jobs: []model.Job{job}, Block: block}}
	w := &diagnosticWorker{onObserve: func() {}}
	c := New(statusRepository{reg: reg}, func(string) (ports.Store, error) { return s, nil }, w, nil)
	return c, s, w
}

func TestDoctorBazelOnlyReportsTheObservedBlock(t *testing.T) {
	c, s, w := blockedBazelFixture()
	block := s.snapshot.Block
	run := func() result {
		return invoke(t.Context(), c, ".", "doctor", "--json", "--bazel", "job-6", "--bazel-output-base", "/private/base")
	}
	if got := run(); got.code != 0 || !json.Valid([]byte(got.stdout)) || strings.Contains(got.stdout, "idle_probe") || strings.Contains(got.stdout, "private") || got.stderr != "" {
		t.Fatal(got)
	}
	probe := func() result {
		return invoke(t.Context(), c, ".", "doctor", "--json", "--bazel", "job-6", "--probe-idle")
	}
	if got := probe(); got.code != 0 || !strings.Contains(got.stdout, `"idle_probe":"command_result"`) || strings.Contains(got.stdout, "private") || got.stderr != "" {
		t.Fatal(got)
	}
	if got := invoke(t.Context(), c, ".", "doctor", "--bazel", "job-6", "--probe-idle"); got.code != 0 || !strings.Contains(got.stdout, "Live server check: command_result") || strings.Contains(got.stdout, "No command was sent") {
		t.Fatal(got)
	}
	w.onObserve = func() { block.Token, block.Active.Token = "replacement", "replacement" }
	if got := run(); got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "block changed") {
		t.Fatal("returned an observation for a different block", got)
	}
	w.onObserve = func() { t.Fatal("observed a released job") }
	s.snapshot.Block = nil
	if got := run(); got.code != 1 || got.stdout != "" || strings.Contains(got.stderr, "private") {
		t.Fatal("fell back to ordinary doctor for an ineligible job", got)
	}
}

func TestRecheckReportStaysWithTheRefusedBlock(t *testing.T) {
	c, s, w := blockedBazelFixture()
	_, token := s.snapshot.JobRecheck(s.snapshot.Jobs[0])
	if token == "" {
		t.Fatal("expected an eligible job")
	}
	q := queue{reg: s.snapshot.Registration, store: s}
	cause := &ports.BazelRefusal{Code: "client_connected", Err: errors.New("private text [bazel:untrusted]")}
	cmd := &command{name: "recheck", jobRef: "job-6", ifBlock: token}
	count := 0
	w.onObserve = func() { count++ }
	got := c.recheckFailure(t.Context(), q, cmd, cause)
	if !errors.Is(got, cause) || !strings.HasPrefix(got.Error(), cause.Error()+"\n") || count != 1 {
		t.Fatalf("lost refusal or observed more than once: %v, %d", got, count)
	}
	lines := strings.Split(got.Error(), "\n")
	line := lines[len(lines)-1]
	var report ports.BazelReport
	if err := json.Unmarshal([]byte(line), &report); err != nil || report.Job != "job-6" ||
		report.AtRecheck != "client_connected" || report.Observation != "live_records_match" ||
		report.IdleProbe != "" || strings.Contains(line, token) || strings.Contains(line, "private") ||
		strings.Contains(line, "untrusted") {
		t.Fatalf("unexpected report: %s", line)
	}

	// No report for a checkout refusal, cancellation or obsolete request.
	w.onObserve = func() { t.Fatal("unexpected observation") }
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.recheckFailure(t.Context(), q, cmd, ports.ErrRecoveryUnsafe); err != ports.ErrRecoveryUnsafe {
		t.Fatalf("ordinary refusal changed: %v", err)
	}
	if err := c.recheckFailure(stopped, q, cmd, cause); err != cause {
		t.Fatalf("cancelled request changed: %v", err)
	}
	cmd.ifBlock = "another admission"
	if err := c.recheckFailure(t.Context(), q, cmd, cause); err != cause {
		t.Fatalf("returned a report for the wrong block: %v", err)
	}
	cmd.ifBlock = token
	w.onObserve = func() { s.snapshot.Block = nil }
	if err := c.recheckFailure(t.Context(), q, cmd, cause); err != cause {
		t.Fatalf("returned a report after the block was cleared: %v", err)
	}
}

func TestDoctorFindsJobsRetainedByEachSlot(t *testing.T) {
	_, store, _ := blockedBazelFixture()
	s := store.snapshot
	s.Jobs[0].Diagnostic.Code = model.DiagToolUnverified
	s.Jobs = append(s.Jobs,
		model.Job{ID: "different", Sequence: 7, Outcome: model.OutcomeFailed},
		model.Job{ID: "waiting", Sequence: 8, Phase: model.PhaseQueued})
	check := func(want string) {
		t.Helper()
		var report doctorReport
		report.record(s)
		if report.QueuedCount == nil || *report.QueuedCount != 1 {
			t.Fatalf("queued count: %+v", report.QueuedCount)
		}
		raw, err := json.Marshal(report.BlockingJobs)
		if err != nil || string(raw) != want {
			t.Fatalf("blocking jobs: %s (%v), want %s", raw, err, want)
		}
	}
	const success = `"job":"job-6","outcome":"succeeded","exit_code":0,"diagnostic_code":"tool_activity_unverified","recheck_available":true}`
	check(`[{"slot":"slot-1",` + success + `]`)
	s.Slots = []model.BuilderSlot{{CheckoutVerified: true}, {Block: s.Block}}
	s.Block = nil
	check(`[{"slot":"slot-2",` + success + `]`)
	s.Slots[0] = model.BuilderSlot{Block: &model.BuilderBlock{Active: &model.ActiveLease{JobID: "different"}}}
	check(`[{"slot":"slot-1","job":"job-7","outcome":"failed","recheck_available":false},{"slot":"slot-2",` + success + `]`)
	s.Slots[0].Block.Active = nil
	s.Slots[1].Block.Active = nil
	check("null")
}
