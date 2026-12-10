package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

const (
	helperDirEnv    = "XQ_STORE_HELPER_DIR"
	helperPrefixEnv = "XQ_STORE_HELPER_PREFIX"
	helperCountEnv  = "XQ_STORE_HELPER_COUNT"
)

// TestMain doubles as a submitter process for the cross-process test.
func TestMain(m *testing.M) {
	if dir := os.Getenv(helperDirEnv); dir != "" {
		os.Exit(runHelper(dir, os.Getenv(helperPrefixEnv), os.Getenv(helperCountEnv)))
	}
	os.Exit(m.Run())
}

func runHelper(dir, prefix, count string) int {
	n, err := strconv.Atoi(count)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	s, err := New(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		if _, err := s.Enqueue(context.Background(), id, request(id), at(i)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return 0
}

// checkFIFO asserts that every job is present once with gap-free sequences.
func checkFIFO(t *testing.T, snap model.QueueSnapshot, want int) {
	t.Helper()
	if len(snap.Jobs) != want {
		t.Fatalf("got %d jobs, want %d", len(snap.Jobs), want)
	}
	seen := map[string]bool{}
	for i, j := range snap.Jobs {
		if j.Sequence != uint64(i+1) {
			t.Fatalf("job %d has sequence %d", i, j.Sequence)
		}
		if seen[j.ID] {
			t.Fatalf("duplicate job %s", j.ID)
		}
		seen[j.ID] = true
	}
}

func TestConcurrentSubmitters(t *testing.T) {
	base := newStore(t, model.BuilderDedicated)
	const submitters, perSubmitter = 16, 4
	var wg sync.WaitGroup
	errs := make(chan error, submitters*perSubmitter)
	for g := 0; g < submitters; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			// Each submitter has its own store and lock descriptor, like a process.
			s := newStoreAt(t, base.Dir())
			for i := 0; i < perSubmitter; i++ {
				id := fmt.Sprintf("job-%d-%d", g, i)
				adm, err := s.Enqueue(context.Background(), id, request(id), at(i))
				if err == nil && (!adm.Created || adm.Job.ID != id) {
					err = fmt.Errorf("unexpected admission %+v", adm)
				}
				if err != nil {
					errs <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	checkFIFO(t, mustSnapshot(t, base), submitters*perSubmitter)
}

func TestConcurrentSubmitterProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes")
	}
	base := newStore(t, model.BuilderDedicated)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const processes, perProcess, inProcess = 4, 10, 10
	var cmds []*exec.Cmd
	for p := 0; p < processes; p++ {
		cmd := exec.Command(exe, "-test.run=^$")
		cmd.Env = append(os.Environ(),
			helperDirEnv+"="+base.Dir(),
			helperPrefixEnv+"="+fmt.Sprintf("proc%d", p),
			helperCountEnv+"="+strconv.Itoa(perProcess))
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	if code := runHelper(base.Dir(), "local", strconv.Itoa(inProcess)); code != 0 {
		t.Fatalf("in-process submitter exited %d", code)
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("submitter process: %v", err)
		}
	}
	checkFIFO(t, mustSnapshot(t, base), processes*perProcess+inProcess)
}

func TestConcurrentDuplicateRequests(t *testing.T) {
	ctx := context.Background()
	base := newStore(t, model.BuilderDedicated)
	req := request("test")
	req.RequestID = "agent-retry"
	const n = 12

	var wg sync.WaitGroup
	results := make([]Admission, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := newStoreAt(t, base.Dir())
			results[i], errs[i] = s.Enqueue(ctx, token("cand", i), req, at(i))
		}(i)
	}
	wg.Wait()
	created := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if results[i].Created {
			created++
		}
		if results[i].Job.ID != results[0].Job.ID || results[i].Job.Sequence != 1 {
			t.Fatalf("retry %d got job %+v", i, results[i].Job)
		}
	}
	if created != 1 {
		t.Fatalf("%d submissions created a job, want 1", created)
	}

	// Matching and mismatched retries race against the admitted request.
	mismatched := cloneRequest(req)
	mismatched.Argv = append(mismatched.Argv, "-other")
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := newStoreAt(t, base.Dir())
			r := req
			if i%2 == 1 {
				r = mismatched
			}
			results[i], errs[i] = s.Enqueue(ctx, token("late", i), r, at(n+i))
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if i%2 == 1 {
			if !errors.Is(errs[i], ports.ErrRequestConflict) {
				t.Fatalf("mismatched retry %d: %v", i, errs[i])
			}
			continue
		}
		if errs[i] != nil || results[i].Created || results[i].Job.ID != results[0].Job.ID {
			t.Fatalf("matching retry %d = %+v, %v", i, results[i], errs[i])
		}
	}
	checkFIFO(t, mustSnapshot(t, base), 1)
}

// A pause that returns before a claim begins must prevent that claim, and a
// claim that wins the race takes only the oldest job.
func TestPauseRacingClaim(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 25; iter++ {
		base := newStore(t, model.BuilderMain)
		mustEnqueue(t, base, "job-01", request("one"), at(0))
		mustEnqueue(t, base, "job-02", request("two"), at(1))

		var wg sync.WaitGroup
		var claim ClaimResult
		var claimErr, pauseErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			claim, claimErr = newStoreAt(t, base.Dir()).Claim(ctx, "lease-1", at(2))
		}()
		go func() {
			defer wg.Done()
			_, pauseErr = newStoreAt(t, base.Dir()).Pause(ctx, false, at(2))
		}()
		wg.Wait()
		if claimErr != nil || pauseErr != nil {
			t.Fatal(claimErr, pauseErr)
		}
		snap := mustSnapshot(t, base)
		if !snap.Paused {
			t.Fatal("pause was lost")
		}
		if claim.Job != nil && (claim.Job.ID != "job-01" || snap.Active == nil || snap.Active.JobID != "job-01") {
			t.Fatalf("racing claim took %+v", claim.Job)
		}
		if claim.Job == nil && (snap.Active != nil || jobByID(t, snap, "job-01").Phase != model.PhaseQueued) {
			t.Fatalf("claim lost but state changed: %+v", snap)
		}
		if res, err := base.Claim(ctx, "lease-2", at(3)); err != nil || res.Job != nil {
			t.Fatalf("claim after pause = %+v, %v", res, err)
		}
	}
}

// A pause that arrives as the active job finishes still holds the next job.
func TestPauseAtJobHandoff(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 25; iter++ {
		base := newStore(t, model.BuilderMain)
		mustEnqueue(t, base, "job-01", request("one"), at(0))
		mustEnqueue(t, base, "job-02", request("two"), at(1))
		mustClaim(t, base, "lease-1", at(2))

		var wg sync.WaitGroup
		var finErr, pauseErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, finErr = newStoreAt(t, base.Dir()).Finalize(ctx, "lease-1", Completion{
				Outcome: model.OutcomeSucceeded, FinishedAt: at(3), Process: stoppedResult(0), Safety: verified()})
		}()
		go func() {
			defer wg.Done()
			_, pauseErr = newStoreAt(t, base.Dir()).Pause(ctx, false, at(3))
		}()
		wg.Wait()
		if finErr != nil || pauseErr != nil {
			t.Fatal(finErr, pauseErr)
		}
		if res, err := base.Claim(ctx, "lease-2", at(4)); err != nil || res.Job != nil {
			t.Fatalf("next job dispatched after pause: %+v, %v", res, err)
		}
		if j := jobByID(t, mustSnapshot(t, base), "job-02"); j.Phase != model.PhaseQueued {
			t.Fatalf("job-02 = %+v", j)
		}
	}
}

// Abort-and-pause targets only the job active at that instant. If it wins the
// race, the cancellation supplies the outcome; otherwise the completion stands
// and nothing is aborted. Either way the next job stays queued and paused.
func TestAbortRacingCompletion(t *testing.T) {
	ctx := context.Background()
	outcomes := map[model.JobOutcome]int{}
	for iter := 0; iter < 30; iter++ {
		base := newStore(t, model.BuilderMain)
		mustEnqueue(t, base, "job-01", request("one"), at(0))
		mustEnqueue(t, base, "job-02", request("two"), at(1))
		mustClaim(t, base, "lease-1", at(2))
		if err := base.UpdateActive(ctx, "lease-1", ActiveUpdate{Phase: model.PhaseRunning}); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		var fin model.Job
		var aborted string
		var finErr, pauseErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			fin, finErr = newStoreAt(t, base.Dir()).Finalize(ctx, "lease-1", Completion{
				Outcome: model.OutcomeSucceeded, FinishedAt: at(3), Process: stoppedResult(0), Safety: verified()})
		}()
		go func() {
			defer wg.Done()
			aborted, pauseErr = newStoreAt(t, base.Dir()).Pause(ctx, true, at(3))
		}()
		wg.Wait()
		if finErr != nil || pauseErr != nil {
			t.Fatal(finErr, pauseErr)
		}
		switch {
		case aborted == "job-01" && fin.Outcome == model.OutcomeCancelled:
		case aborted == "" && fin.Outcome == model.OutcomeSucceeded && fin.CancelRequestedAt == nil:
		default:
			t.Fatalf("inconsistent race result: aborted %q, job %+v", aborted, fin)
		}
		outcomes[fin.Outcome]++

		snap := mustSnapshot(t, base)
		next := jobByID(t, snap, "job-02")
		if !snap.Paused || snap.Active != nil || next.Phase != model.PhaseQueued || next.CancelRequestedAt != nil {
			t.Fatalf("after race: %+v", snap)
		}
		if res, err := base.Claim(ctx, "lease-2", at(4)); err != nil || res.Job != nil {
			t.Fatalf("next job dispatched after abort: %+v, %v", res, err)
		}
	}
	t.Logf("race outcomes: %v", outcomes)
}

func TestExclusiveMaintenanceAdmission(t *testing.T) {
	ctx := context.Background()
	base := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, base, "job-01", request("one"), at(0))
	if _, err := base.Pause(ctx, false, at(1)); err != nil {
		t.Fatal(err)
	}
	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := newStoreAt(t, base.Dir())
			errs[i] = s.AcquireMaintenance(ctx, model.MaintenanceLease{
				Token: token("m", i), Owner: model.ProcessIdentity{PID: 100 + i, GroupID: 100 + i, StartID: "s"}})
		}(i)
	}
	wg.Wait()
	winners := 0
	for i, err := range errs {
		switch {
		case err == nil:
			winners++
		case !errors.Is(err, ports.ErrMaintenanceDenied):
			t.Fatalf("acquire %d: %v", i, err)
		}
	}
	if winners != 1 {
		t.Fatalf("%d maintenance owners, want 1", winners)
	}
	// Resuming cannot dispatch around the maintenance lease.
	if err := base.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := base.Claim(ctx, "lease-1", at(2)); err != nil || res.Job != nil {
		t.Fatalf("claim during maintenance = %+v, %v", res, err)
	}
}

// Maintenance and claim race from an unpaused queue: exactly one of them may
// own the builder.
func TestMaintenanceRacingClaim(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 20; iter++ {
		base := newStore(t, model.BuilderDedicated)
		mustEnqueue(t, base, "job-01", request("one"), at(0))
		var wg sync.WaitGroup
		var claim ClaimResult
		var claimErr, maintErr, pauseErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			claim, claimErr = newStoreAt(t, base.Dir()).Claim(ctx, "lease-1", at(1))
		}()
		go func() {
			defer wg.Done()
			s := newStoreAt(t, base.Dir())
			if _, pauseErr = s.Pause(ctx, false, at(1)); pauseErr == nil {
				maintErr = s.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "m-1"})
			}
		}()
		wg.Wait()
		if claimErr != nil || pauseErr != nil {
			t.Fatal(claimErr, pauseErr)
		}
		owners := 0
		if claim.Job != nil {
			owners++
		}
		if maintErr == nil {
			owners++
		} else if !errors.Is(maintErr, ports.ErrMaintenanceDenied) {
			t.Fatal(maintErr)
		}
		if owners != 1 {
			t.Fatalf("builder owners = %d (claim %v, maintenance %v)", owners, claim.Job != nil, maintErr)
		}
	}
}
