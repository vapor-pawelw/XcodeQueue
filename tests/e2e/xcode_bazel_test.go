//go:build darwin

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The outer command returns Xcode's build failure, not a Bazel status.
// Use a stand-in for Xcode so we can reliably leave one group member to
// clean up. The client, JVM, command lock and released worker are real.
func TestXcodeBazelFailure(t *testing.T) {
	bazel := localBazel(t)
	for _, mode := range []string{"automatic", "warm", "busy", "upgrade", "retired", "remembered"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			current := f.xq
			legacy := mode == "upgrade" || mode == "retired"
			if legacy {
				f.xq = releasedBinary(t, "fecfd94")
			}
			if mode == "retired" {
				f.initPool()
			} else {
				f.initQueue(f.repo)
			}
			before := f.checkoutState(f.builder)
			commit := f.commit(f.task, "MODULE.bazel", "module(name=\"fixture\")\n", "test workspace")
			gate := f.releasePath("xcode")
			base := f.path("base")
			idle := "60"
			var survivor string
			if mode == "retired" {
				idle = "5"
				survivor = f.releasePath("xcode-helper")
			}
			if mode == "remembered" {
				// The additional helper outlives the exit grace period. By
				// the time of recheck the custom JVM will have retired too.
				idle = "18"
				survivor = f.releasePath("xcode-helper")
			}
			args := []string{"--ignore_all_rc_files", "--output_user_root=" + f.path("cache"), "--output_base=" + base, "--max_idle_secs=" + idle}
			pidFile := filepath.Join(base, "server", "server.pid.txt")
			t.Cleanup(func() {
				if exists(pidFile) {
					if x := f.runBinary(f.builder, nil, bazel, append(args, "shutdown")...); x.code != 0 {
						t.Errorf("stop fixture server: %s", x)
					}
				}
			})
			// A reused JVM retains the earlier job's process marker.
			var warmPID int
			if mode == "warm" {
				command := append([]string{bazel}, args...)
				first, _ := f.submit(f.task, nil, append(command, "info", "--nofetch", "workspace"))
				if j, out := f.waitDone(first); j.Outcome != "succeeded" || j.Diagnostic != nil {
					t.Fatalf("could not warm up Bazel: %s", out)
				}
				warmPID = pidFrom(t, pidFile)
			}
			// A FIFO keeps the Bazel client present through a worker sample,
			// even on a fast machine. Hide the output path inside the wrapper.
			xcode := filepath.Join(f.bin, "xcodebuild")
			writeFile(t, xcode, `#!/bin/sh
set -eu
[ "$1" = test ]
helper=$2
gate=$3
logs=$4
bazel=$5
idle=$6
mkfifo "$gate.profile"
(
    "$helper" "await=$logs/$XQ_JOB_ID.daemons"
    cat "$gate.profile" >/dev/null
) &
reader=$!
"$bazel" --ignore_all_rc_files --output_user_root="$(dirname "$gate")/cache" --output_base="$(dirname "$gate")/base" --max_idle_secs="$idle" info --nofetch --profile="$gate.profile" workspace
wait "$reader"
if [ -n "$7" ]; then "$helper" "escape=$7" "await=$7.pid"; fi
"$helper" "onsignal=$gate.stopped" "touch=$gate.pid" "sleep=30s" &
"$helper" "await=$gate.pid"
if [ "$8" = busy ]; then "$helper" "await=$gate"; fi
echo "fixture test failed"
exit 65
`)
			if err := os.Chmod(xcode, 0755); err != nil {
				t.Fatal(err)
			}
			id, _ := f.submit(f.task, nil, []string{"xcodebuild", "test", fixtureBinary, gate, filepath.Join(f.stateDir, "logs"), bazel, idle, survivor, mode})
			var job jobStatus
			var outcome result
			if mode == "busy" {
				f.awaitFile(gate + ".pid")
				f.holdBazelCommand(bazel, args, func() {
					f.release(gate)
					job, outcome = f.waitDone(id)
					if job.RecheckToken == "" || job.Diagnostic == nil || job.Diagnostic.Code != "tool_activity_unverified" ||
						!strings.Contains(job.Diagnostic.Message, "exited with code 65") || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
						t.Fatalf("busy JVM should hold the failed job's checkout: %s", outcome)
					}
				})
			} else {
				job, outcome = f.waitDone(id)
			}
			if job.Outcome != "failed" || job.ExitCode == nil || *job.ExitCode != 65 || !exists(gate+".stopped") {
				t.Fatalf("expected a failed Xcode job with group cleanup: %s\n%s", outcome, f.ok(f.task, "logs", id).stdout)
			}
			server := pidFrom(t, pidFile)
			if warmPID != 0 && server != warmPID {
				t.Fatal("expected to reuse the original server")
			}
			location := filepath.Join(f.stateDir, "logs", f.storedJobID(id)+".bazel")
			if mode == "automatic" || mode == "warm" {
				if exists(location) {
					t.Fatal("healthy job retained an unnecessary location record")
				}
				if job.Diagnostic != nil || job.RecheckToken != "" || !strings.Contains(f.ok(f.repo, "logs", id).stdout, "verified idle Bazel server") {
					t.Fatalf("idle server not verified after Xcode exit: %s", outcome)
				}
			} else {
				if legacy && (job.Diagnostic == nil || job.Diagnostic.Code != "tool_activity_unverified" ||
					!strings.Contains(job.Diagnostic.Message, "requires a completed client") || job.RecheckToken != "") {
					t.Fatalf("released worker did not reproduce the block: %s", outcome)
				}
				f.waitWorkerExit()
				f.xq = current
				f.ok(f.task, "pause")
				token := f.job(id).RecheckToken
				if token == "" {
					t.Fatal("no recheck offered for the blocked Xcode test")
				}
				if got := f.ok(f.task, "status", id).stdout; !strings.Contains(got, "for "+id) ||
					!strings.Contains(got, "--if-block "+token) || strings.Contains(got, f.storedJobID(id)) {
					t.Fatalf("status should identify one public job and its recheck: %s", got)
				}
				if report := f.bazelReport(id, base); !report.ClientRecorded || (legacy && report.AtExit != "client_completion") {
					t.Fatalf("missing the original client diagnosis: %+v", report)
				}
				if mode == "retired" {
					f.checkRetiredBazel(id, token, base, commit, server, survivor, true)
				} else if mode == "remembered" {
					info, err := os.Stat(location)
					if err != nil || info.Mode().Perm() != 0600 || !strings.Contains(readFile(t, location), base) {
						t.Fatalf("no private output location after refusal: %v", err)
					}
					f.release(survivor)
					f.eventually("original fixture JVM retired", func() (bool, string) {
						return !alive(server) && !exists(pidFile), "server still live"
					})
					report := f.bazelReport(id, base)
					if report.Observation != "no_live_candidates" || report.OutputBase != "retired_records_match" {
						t.Fatalf("did not find the wrapper's original output base: %+v", report)
					}
					f.refuse(f.task, "recheck", id, "--if-block", token, "--bazel-output-base", f.path("cache"))
					f.ok(f.task, "recheck", id, "--if-block", token)
					if exists(pidFile) || !f.recheckStatus().ReadyToEdit {
						t.Fatal("recheck restarted Bazel or failed to restore the checkout")
					}
				} else {
					f.refuse(f.task, "recover")
					f.checkLiveBazelReport(id, base, commit, token, server)
					check := []string{"recheck", id, "--if-block", token}
					f.refuse(f.task, append(check, "--bazel-output-base", base)...)
					f.holdBazelCommand(bazel, args, func() { f.refuse(f.task, check...) })
					if f.job(id).RecheckToken != token || !alive(server) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
						t.Fatal("refusal changed the client block, server, checkout or pin")
					}
					f.ok(f.task, check...)
					f.refuse(f.task, check...)
					if !f.recheckStatus().ReadyToEdit {
						t.Fatal("pause or edit clearance lost")
					}
				}
				done, r := f.waitDone(id)
				if done.Outcome != "failed" || done.ExitCode == nil || *done.ExitCode != 65 || done.Diagnostic == nil ||
					*done.Diagnostic != *job.Diagnostic || done.RecheckToken != "" || r.code != 1 {
					t.Fatalf("recheck changed the original failure: %s", r)
				}
			}
			f.waitRefReleased(id)
			if got := f.checkoutState(f.builder); got != before || f.recheckStatus().Builder.Health != "healthy" ||
				(mode != "retired" && mode != "remembered" && !alive(server)) || !strings.Contains(f.ok(f.task, "logs", id).stdout, "fixture test failed") {
				t.Fatalf("lost builder state, server or original test output: %+v", got)
			}
		})
	}
}
