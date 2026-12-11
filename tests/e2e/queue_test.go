package e2e

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/store"
)

// TestFIFOWithSimultaneousSubmitters starts concurrent xq run clients from
// two worktrees. Every job gets a unique admission sequence and the worker
// runs them one at a time in that order. Two clients that share a request
// ID receive one job.
func TestFIFOWithSimultaneousSubmitters(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	second := filepath.Join(f.root, "task2")
	f.git(f.repo, "worktree", "add", "-q", "-b", "task2", second)
	f.commit(second, "app/VERSION", "v-task2\n", "task2 change")

	order := f.path("order.log")
	const clients = 8
	type submission struct {
		label  string
		stdout bytes.Buffer
		stderr bytes.Buffer
		err    error
	}
	subs := make([]*submission, clients+2)
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range subs {
		s := &submission{label: fmt.Sprintf("job%02d", i)}
		subs[i] = s
		dir := f.task
		if i%2 == 1 {
			dir = second
		}
		args := []string{"run", "--"}
		if i >= clients {
			// Two racing replays of one request.
			s.label = "shared"
			args = []string{"run", "--request-id", "shared-request", "--"}
			dir = f.task
		}
		args = append(args, fixtureArgv("order="+order, "begin="+s.label, "sleep=30ms", "end="+s.label)...)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cmd, err := f.startXQ(ctx, dir, &s.stdout, &s.stderr, args...)
			if err == nil {
				err = cmd.Wait()
			}
			s.err = err
		}()
	}
	close(start)
	wg.Wait()

	ids := map[string]string{} // job ID -> label
	for _, s := range subs {
		id := strings.TrimSpace(s.stdout.String())
		if s.err != nil || !strings.HasPrefix(id, "job-") {
			t.Fatalf("submitter %s: %v\nstdout: %s\nstderr: %s", s.label, s.err, s.stdout.String(), s.stderr.String())
		}
		if prev, dup := ids[id]; dup && (prev != "shared" || s.label != "shared") {
			t.Fatalf("job ID %s returned to %s and %s", id, prev, s.label)
		}
		ids[id] = s.label
	}
	if len(ids) != clients+1 {
		t.Fatalf("got %d distinct jobs, want %d (shared request deduplicated): %v", len(ids), clients+1, ids)
	}

	var jobs []jobStatus
	f.eventually("all jobs to finish", func() (bool, string) {
		q := f.status()
		jobs = q.Jobs
		for _, j := range jobs {
			if j.Outcome == "" {
				return false, j.ID + " " + j.state()
			}
		}
		return len(jobs) == len(ids), fmt.Sprint(len(jobs))
	})
	var want []string
	for i, j := range jobs {
		if j.Sequence != uint64(i+1) || j.ID != fmt.Sprintf("job-%d", i+1) || ids[j.ID] == "" || j.Outcome != "succeeded" {
			t.Fatalf("job %d: %+v", i, j)
		}
		want = append(want, ids[j.ID])
	}

	// The order log shows strictly serialized runs in admission order.
	var got []string
	var lastEnd int64
	open := ""
	for _, line := range strings.Split(strings.TrimSpace(readFile(t, order)), "\n") {
		fields := strings.Fields(line)
		at, _ := strconv.ParseInt(fields[2], 10, 64)
		switch fields[0] {
		case "begin":
			if open != "" || at < lastEnd {
				t.Fatalf("%s began while %s ran:\n%s", fields[1], open, readFile(t, order))
			}
			open = fields[1]
			got = append(got, fields[1])
		case "end":
			if open != fields[1] {
				t.Fatalf("unbalanced order log:\n%s", readFile(t, order))
			}
			open, lastEnd = "", at
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("execution order %v, want admission order %v", got, want)
	}
	for id := range ids {
		f.waitRefReleased(id)
	}
	f.waitWorkerExit()
}

func TestNumberedReferencesSurviveWorkerRestart(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)

	// Seed a pinned request as an earlier client would have stored it.
	const legacyID = "job-ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	commit := f.git(f.task, "rev-parse", "HEAD")
	started, release := f.path("legacy-started"), f.releasePath("legacy")
	argv := fixtureArgv("touch="+started, "await="+release, "say=legacy-output")
	request := model.JobRequest{
		RequestID: "legacy-request",
		Source:    model.Source{Worktree: f.task, WorkingDir: ".", Commit: commit, Branch: "task"},
		Argv:      argv,
	}
	f.git(f.repo, "update-ref", "refs/xcodequeue/jobs/"+legacyID, commit)
	state, err := store.New(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if admission, err := state.Enqueue(t.Context(), legacyID, request, time.Now()); err != nil || !admission.Created {
		t.Fatalf("seed legacy job: %+v, %v", admission, err)
	}

	options := []string{"--request-id", request.RequestID}
	first, result := f.submit(f.task, options, argv)
	if first != "job-1" || !strings.Contains(result.stderr, "Selected commit "+commit) {
		t.Fatalf("replayed legacy request:\n%s", result)
	}
	f.awaitFile(started)
	previousWorker := f.workerPID()
	if previousWorker <= 0 || f.status().ActiveJobID != first || f.pin(legacyID) != commit {
		t.Fatalf("legacy job was not active and pinned in worker %d", previousWorker)
	}
	f.release(release)
	if wait := f.ok(f.repo, "wait", legacyID, "--timeout", stepTimeout.String()); !strings.Contains(wait.stdout, "Job "+first+" succeeded") {
		t.Fatalf("wait with legacy ID:\n%s", wait)
	}
	if current, legacy := f.ok(f.repo, "status", first, "--json"), f.ok(f.repo, "status", legacyID, "--json"); current.stdout != legacy.stdout ||
		!strings.Contains(current.stdout, `"id":"job-1"`) {
		t.Fatalf("status references differ:\n%s\n%s", current, legacy)
	}
	if current, legacy := f.ok(f.repo, "logs", first), f.ok(f.repo, "logs", legacyID); current.stdout != legacy.stdout ||
		!strings.Contains(current.stdout, "legacy-output") {
		t.Fatalf("log references differ:\n%s\n%s", current, legacy)
	}
	f.waitRefReleased(first)
	f.waitWorkerExit()

	// Ask another CLI process in the main worktree to start a new worker.
	started, release = f.path("next-started"), f.releasePath("next")
	second, result := f.submit(f.repo, nil, fixtureArgv("touch="+started, "await="+release))
	if second != "job-2" {
		t.Fatalf("submission after worker exit:\n%s", result)
	}
	f.awaitFile(started)
	if worker := f.workerPID(); worker <= 0 || worker == previousWorker {
		t.Fatalf("expected a replacement worker, previous PID %d, current PID %d", previousWorker, worker)
	}
	if replay, result := f.submit(f.task, options, argv); replay != first {
		t.Fatalf("legacy request replay after worker restart:\n%s", result)
	}
	third, result := f.submit(f.task, nil, fixtureArgv("say=third"))
	if third != "job-3" {
		t.Fatalf("next submission from linked worktree:\n%s", result)
	}
	f.release(release)
	for _, reference := range []string{second, third} {
		if job, wait := f.waitDone(reference); job.Outcome != "succeeded" {
			t.Fatalf("job %s: %+v\n%s", reference, job, wait)
		}
		f.waitRefReleased(reference)
	}
	f.waitWorkerExit()

	// An unrelated repository has its own admission sequence.
	f.initQueue(f.other)
	if reference, result := f.submit(f.other, nil, fixtureArgv("say=independent")); reference != first {
		t.Fatalf("first submission in unrelated repository:\n%s", result)
	}
	f.ok(f.other, "wait", first, "--timeout", stepTimeout.String())
	f.waitWorkerExit()
}

// TestDetachedClientsAndTimeouts covers detached submitters and waiters,
// the client wait timeout, the queue wait timeout and the run timeout.
func TestDetachedClientsAndTimeouts(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	builderBefore := f.checkoutState(f.builder)

	// Job A blocks the builder until released. Its submitter has exited.
	startedA, releaseA := f.path("a-started"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("touch="+startedA, "await="+releaseA, "say=a-done"))
	f.awaitFile(startedA)

	// B can wait in the queue for at most 300ms. It expires behind A.
	ranB := f.path("b-ran")
	b, _ := f.submit(f.task, []string{"--wait-timeout", "300ms"}, fixtureArgv("touch="+ranB))
	// C waits without a queue timeout and has a 300ms run timeout.
	stoppedC, startedC := f.path("c-signalled"), f.path("c-started")
	c, _ := f.submit(f.task, []string{"--run-timeout", "300ms"},
		fixtureArgv("onsignal="+stoppedC, "touch="+startedC, "sleep=1m"))

	// A client wait timeout leaves the job running.
	w := f.run(f.task, "wait", a, "--timeout", "200ms")
	if w.code != 124 || !strings.Contains(w.stderr, "Timed out waiting for job "+a) {
		t.Fatalf("client wait timeout:\n%s", w)
	}
	if job := f.job(a); job.Phase != "running" {
		t.Fatalf("job A after a client timeout: %+v", job)
	}

	// A waiting client killed mid-wait does not affect the job.
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var waitOut bytes.Buffer
	waiter, err := f.startXQ(ctx, f.task, &waitOut, &waitOut, "wait", a, "--timeout", "1m")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := waiter.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = waiter.Wait()

	// B expires and wait reports its terminal outcome while A still holds the builder.
	wb := f.run(f.task, "wait", b, "--timeout", "5s")
	jobB := f.job(b)
	if jobB.Outcome != "timed_out" || jobB.ClaimedAt != nil || jobB.StartedAt != nil || jobB.ExitCode != nil ||
		jobB.Diagnostic == nil || jobB.Diagnostic.Code != "wait_timeout" || wb.code != 1 || exists(ranB) {
		t.Fatalf("expired job B while A holds the builder: %+v\n%s", jobB, wb)
	}
	f.waitRefReleased(b)
	if job := f.job(a); job.Phase != "running" {
		t.Fatalf("job A after waiter death: %+v", job)
	}

	f.release(releaseA)
	if job, w := f.waitDone(a); job.Outcome != "succeeded" {
		t.Fatalf("job A %+v\n%s", job, w)
	}
	if logs := f.ok(f.task, "logs", a); !strings.Contains(logs.stdout, "a-done") {
		t.Fatalf("job A logs:\n%s", logs)
	}

	jobC, wc := f.waitDone(c)
	if jobC.Outcome != "timed_out" || wc.code == 0 || jobC.StartedAt == nil {
		t.Fatalf("job C %+v\n%s", jobC, wc)
	}
	if !exists(startedC) || !exists(stoppedC) {
		t.Fatalf("job C did not start (%v) or was not signalled (%v)", exists(startedC), exists(stoppedC))
	}
	if pid := pidFrom(t, stoppedC); alive(pid) {
		t.Fatalf("timed out child %d is still alive", pid)
	}
	if jobC.RunSeconds == nil || *jobC.RunSeconds < 0.3 || *jobC.RunSeconds > 20 {
		t.Fatalf("job C run duration %+v", jobC.RunSeconds)
	}
	if exists(ranB) {
		t.Fatal("expired job B ran its command")
	}
	q := f.status()
	if q.Builder.Health != "healthy" || len(q.Jobs) != 3 {
		t.Fatalf("queue after timeouts %+v", q)
	}
	for _, id := range []string{a, c} {
		f.waitRefReleased(id)
	}

	// While paused and idle, the worker stays to expire a waiting job.
	f.ok(f.task, "pause")
	ranD := f.path("d-ran")
	d, _ := f.submit(f.task, []string{"--wait-timeout", "200ms"}, fixtureArgv("touch="+ranD))
	jobD := f.waitState(d, "timed_out")
	if jobD.ClaimedAt != nil || exists(ranD) || jobD.FinishedAt == nil || jobD.FinishedAt.Sub(jobD.AdmittedAt) > 10*time.Second {
		t.Fatalf("paused wait timeout: %+v", jobD)
	}
	f.waitRefReleased(d)
	f.ok(f.task, "resume")
	f.waitWorkerExit()
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder after timeouts %+v, want %+v", got, builderBefore)
	}
}

func pidFrom(t *testing.T, path string) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, path)))
	if err != nil {
		t.Fatalf("pid in %s: %v", path, err)
	}
	return pid
}
