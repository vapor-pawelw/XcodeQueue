//go:build darwin

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A successful wrapper leaves a long-lived service outside its group and a
// helper that requires cleanup. The warm server is real. A separate client
// later rewrites the same startup file without replacing that JVM.
func TestBazelLaterClient(t *testing.T) {
	bazel := localBazel(t)
	for _, version := range []string{"released", "current"} {
		t.Run(version, func(t *testing.T) {
			f := newFixture(t)
			current := f.xq
			if version == "released" {
				f.xq = releasedBinary(t, "ef64175")
			}
			installBazelWorkspace(f, `#!/bin/sh
set -eu
helper=$1
gate=$2
root=$(dirname "$gate")
"$3" --ignore_all_rc_files --output_user_root="$root/cache" --output_base="$root/base" --max_idle_secs=18 info --nofetch workspace
"$helper" "escape=$gate" "await=$gate.pid"
"$helper" "onsignal=$gate.stopped" "touch=$gate.ready" "sleep=30s" &
"$helper" "await=$gate.ready"
`)
			f.initQueue(f.repo)
			before := f.checkoutState(f.builder)
			commit := f.commit(f.task, "app/VERSION", "test\n", "test")
			base := f.path("base")
			args := []string{"--ignore_all_rc_files", "--output_user_root=" + f.path("cache"), "--output_base=" + base, "--max_idle_secs=18"}
			pidFile := filepath.Join(base, "server", "server.pid.txt")
			t.Cleanup(func() {
				if exists(pidFile) {
					if x := f.runBinary(f.builder, nil, bazel, append(args, "shutdown")...); x.code != 0 {
						t.Errorf("stop fixture server: %s", x)
					}
				}
			})
			info := func() int {
				t.Helper()
				if r := f.runBinary(f.builder, nil, bazel, append(args, "info", "--nofetch", "workspace")...); r.code != 0 {
					t.Fatal(r)
				}
				return pidFrom(t, pidFile)
			}
			server := info()
			gate := f.releasePath("service")
			service := copyBazel(t, fixtureBinary, "SWBBuildService")
			id, _ := f.submit(filepath.Join(f.task, "app"), nil, []string{"./steve", service, gate, bazel})
			job, result := f.waitDone(id)
			if job.Outcome != "succeeded" || job.ExitCode == nil || *job.ExitCode != 0 || job.Diagnostic == nil ||
				job.Diagnostic.Code != "tool_activity_unverified" || job.RecheckToken == "" || !exists(gate+".stopped") {
				t.Fatalf("expected a successful job with a process block: %s", result)
			}
			f.waitWorkerExit()
			helper := pidFrom(t, gate+".pid")
			f.release(gate)
			f.eventually("service exit", func() (bool, string) { return !alive(helper), "service still active" })
			location := filepath.Join(f.stateDir, "logs", f.storedJobID(id)+".bazel")
			if !exists(location) || info() != server {
				t.Fatal("expected the original worker's receipt and a later client on the same server")
			}
			f.eventually("original fixture JVM retirement", func() (bool, string) {
				return !alive(server) && !exists(pidFile), "server still live"
			})
			if version == "released" {
				old := f.bazelReport(id, base)
				if old.OutputBase != "later_or_stale_client" || old.ClientRecordIssue != "after_exit" {
					t.Fatalf("did not reproduce the released refusal: %+v", old)
				}
			}
			f.xq = current
			check := []string{"recheck", id, "--if-block", job.RecheckToken}
			f.refuse(f.task, "recover")
			f.refuse(f.task, "recheck", id, "--if-block", "old-"+job.RecheckToken)
			// A user-supplied path cannot redirect the worker's observation.
			f.refuse(f.task, append(check, "--bazel-output-base", f.path("cache"))...)
			// A cooperating client between discovery and startup still owns
			// the output base. Both doctor and recheck must defer to it.
			lock, err := os.OpenFile(filepath.Join(base, "lock"), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			fl := syscall.Flock_t{Type: syscall.F_WRLCK, Len: 1}
			if err := syscall.FcntlFlock(lock.Fd(), syscall.F_SETLK, &fl); err != nil {
				t.Fatal(err)
			}
			if busy := f.bazelReport(id, base); busy.OutputBase != "startup_busy" {
				t.Fatalf("missed startup lock: %+v", busy)
			}
			refusal := f.refusedBazelReport(f.refuse(f.task, check...), id, job.RecheckToken)
			if refusal.AtRecheck != "startup_busy" || refusal.OutputBase != "startup_busy" {
				t.Fatalf("lost the reason for the guarded refusal: %+v", refusal)
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			want := "server_identity"
			if version == "released" {
				want = "base_identity"
			}
			got := f.bazelReport(id, base)
			if got.Observation != "no_live_candidates" || got.AtExit != "marked_non_java" ||
				got.WorkerRecord != want || got.OutputBase != "retired_records_match" || got.ClientRecordIssue != "after_exit" ||
				got.ClientRecordOffsetMS == nil || *got.ClientRecordOffsetMS <= 0 ||
				f.job(id).RecheckToken != job.RecheckToken || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
				t.Fatalf("unexpected report or changed job, pin or checkout: %+v", got)
			}
			text := f.ok(f.task, "doctor", "--bazel", id).stdout
			if !strings.Contains(text, "Original worker record: "+want) || !strings.Contains(text, "after_exit") ||
				!strings.Contains(text, "xq recheck "+id+" --if-block TOKEN") || strings.Contains(text, job.RecheckToken) || strings.Contains(text, f.root) {
				t.Fatalf("missing or unsafe recheck instructions: %s", text)
			}
			f.ok(f.task, check...)
			f.waitRefReleased(id)
			done := f.job(id)
			if done.Outcome != "succeeded" || done.ExitCode == nil || *done.ExitCode != 0 || done.RecheckToken != "" ||
				f.recheckStatus().Builder.Health != "healthy" || f.checkoutState(f.builder) != before || exists(pidFile) {
				t.Fatal("lost original result, failed to restore the checkout or restarted Bazel")
			}
			f.refuse(f.task, check...)
		})
	}
}
