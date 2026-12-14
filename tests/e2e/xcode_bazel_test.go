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
	executable := localBazel(t)
	for _, mode := range []string{
		"automatic", "warm", "busy", "busy-warm", "upgrade", "retired", "remembered",
		"zsh", "remapped", "released-zsh", "released-zsh-retired", "lost-evidence",
	} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			current := f.xq
			legacy := mode == "upgrade" || mode == "retired"
			wrappedUpgrade := strings.HasPrefix(mode, "released-zsh")
			groupCleanup := !wrappedUpgrade && mode != "lost-evidence"
			bazel := executable
			if legacy || wrappedUpgrade {
				bazel = legacyBazel(t, executable)
			} else if mode == "busy-warm" {
				// Neither the old job's marker nor the client's filename
				// identifies the active command in this builder.
				bazel = copyBazel(t, executable, "build-tool")
			}
			if legacy {
				f.xq = releasedBinary(t, "fecfd94")
			} else if wrappedUpgrade {
				f.xq = releasedBinary(t, "c5c628d")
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
			if mode == "retired" || mode == "released-zsh-retired" {
				idle = "5"
				survivor = f.releasePath("xcode-helper")
			}
			if mode == "remembered" || mode == "lost-evidence" {
				// The helper outlives the exit grace period. Exercise a JVM
				// retiring both after and during the wait for that helper.
				idle = "18"
				if mode == "lost-evidence" {
					idle = "4"
				}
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
			if mode == "warm" || mode == "busy-warm" {
				command := append([]string{bazel}, args...)
				first, _ := f.submit(f.task, nil, append(command, "info", "--nofetch", "workspace"))
				if j, out := f.waitDone(first); j.Outcome != "succeeded" || j.Diagnostic != nil {
					t.Fatalf("could not warm up Bazel: %s", out)
				}
				warmPID = pidFrom(t, pidFile)
			}
			// The output base is a detail of the project wrapper.
			xcode := filepath.Join(f.bin, "xcodebuild")
			writeFile(t, xcode, `#!/bin/sh
set -eu
[ "$1" = test ]
helper=$2
gate=$3
bazel=$4
idle=$5
"$bazel" --ignore_all_rc_files --output_user_root="$(dirname "$gate")/cache" --output_base="$(dirname "$gate")/base" --max_idle_secs="$idle" info --nofetch workspace
if [ -n "$6" ]; then "$helper" "escape=$6" "await=$6.pid"; fi
case "$7" in
    released-zsh*|lost-evidence) echo "fixture test failed"; exit 65 ;;
esac
"$helper" "onsignal=$gate.stopped" "touch=$gate.pid" "sleep=30s" &
"$helper" "await=$gate.pid"
case "$7" in busy|busy-warm) "$helper" "await=$gate" ;; esac
echo "fixture test failed"
exit 65
`)
			if err := os.Chmod(xcode, 0755); err != nil {
				t.Fatal(err)
			}
			argv := []string{"xcodebuild", "test", fixtureBinary, gate, bazel, idle, survivor, mode}
			wantExit := 65
			switch {
			case mode == "zsh" || wrappedUpgrade || mode == "lost-evidence":
				argv = append([]string{"/bin/zsh", "-fc", `"$@"; exit $?`, "run-tests"}, argv...)
			case mode == "remapped":
				// Neither the wrapper's name nor its status identifies the tool.
				wantExit = 42
				argv = append([]string{"/usr/bin/env", "CI=1", "/bin/sh", "-c", `"$@" || exit 42`, "ci-step"}, argv...)
			}
			var id string
			if legacy || wrappedUpgrade {
				id = f.submitWithBazelSample(f.task, base, argv)
			} else {
				id, _ = f.submit(f.task, nil, argv)
			}
			var server int
			if mode == "lost-evidence" {
				f.awaitFile(survivor + ".pid")
				server = pidFrom(t, pidFile)
			}
			var job jobStatus
			var outcome result
			if mode == "busy" || mode == "busy-warm" {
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
			if job.Outcome != "failed" || job.ExitCode == nil || *job.ExitCode != wantExit || exists(gate+".stopped") != groupCleanup {
				t.Fatalf("unexpected build or group cleanup result: %s\n%s", outcome, f.ok(f.task, "logs", id).stdout)
			}
			if mode != "lost-evidence" {
				server = pidFrom(t, pidFile)
			} else if exists(pidFile) {
				t.Fatal("expected the JVM to retire during the helper wait")
			}
			if warmPID != 0 && server != warmPID {
				t.Fatal("expected to reuse the original server")
			}
			location := filepath.Join(f.stateDir, "logs", f.storedJobID(id)+".bazel")
			if mode == "automatic" || mode == "warm" || mode == "zsh" || mode == "remapped" {
				if exists(location) {
					t.Fatal("healthy job retained an unnecessary location record")
				}
				if job.Diagnostic != nil || job.RecheckToken != "" || !strings.Contains(f.ok(f.repo, "logs", id).stdout, "verified idle Bazel server") {
					t.Fatalf("idle server not verified after Xcode exit: %s", outcome)
				}
			} else {
				if wrappedUpgrade {
					if job.Diagnostic == nil || job.Diagnostic.Code != "escaped_processes" || job.RecheckToken == "" {
						t.Fatalf("released wrapper did not reproduce the process block: %s", outcome)
					}
					f.refuse(f.task, "doctor", "--bazel", id, "--json")
					f.refuse(f.task, "recheck", id, "--if-block", job.RecheckToken)
				}
				if legacy && (job.Diagnostic == nil || job.Diagnostic.Code != "tool_activity_unverified" ||
					!strings.Contains(job.Diagnostic.Message, "requires a completed client") || job.RecheckToken != "") {
					t.Fatalf("released worker did not reproduce the block: %s", outcome)
				}
				f.waitWorkerExit()
				f.xq = current
				f.ok(f.task, "pause")
				token := f.job(id).RecheckToken
				if token == "" || wrappedUpgrade && token != job.RecheckToken {
					t.Fatal("no recheck offered for the blocked Xcode test")
				}
				if got := f.ok(f.task, "status", id).stdout; !strings.Contains(got, "for "+id) ||
					!strings.Contains(got, "--if-block "+token) || strings.Contains(got, f.storedJobID(id)) {
					t.Fatalf("status should identify one public job and its recheck: %s", got)
				}
				if report := f.bazelReport(id, base); !report.ClientRecorded || (legacy || mode == "released-zsh") && report.AtExit != "client_completion" {
					t.Fatalf("missing the original client diagnosis: %+v", report)
				}
				if mode == "retired" || mode == "released-zsh-retired" {
					f.checkRetiredBazel(id, token, base, commit, server, survivor, true)
				} else if mode == "remembered" || mode == "lost-evidence" {
					info, err := os.Stat(location)
					if err != nil || info.Mode().Perm() != 0600 || !strings.Contains(readFile(t, location), base) {
						t.Fatalf("no private output location after refusal: %v", err)
					}
					f.release(survivor)
					f.eventually("original fixture JVM retired", func() (bool, string) {
						return !alive(server) && !exists(pidFile), "server still live"
					})
					if mode == "lost-evidence" {
						if job.Diagnostic == nil || job.Diagnostic.Code != "server_activity_unverified" {
							t.Fatalf("lost the obligation to verify the server: %s", outcome)
						}
						evidence := strings.TrimSuffix(location, ".bazel") + ".daemons"
						if err := os.Rename(evidence, evidence+".saved"); err != nil {
							t.Fatal(err)
						}
						refused := f.refuse(f.task, "recheck", id, "--if-block", token)
						report := f.refusedBazelReport(refused, id, token)
						if report.AtRecheck != "no_bazel_probe" || report.ClientRecorded ||
							f.jobRef(id) != commit || f.job(id).RecheckToken != token || f.checkoutState(f.builder).Head != commit {
							t.Fatal("an empty scan cleared a failed daemon job without its evidence")
						}
						if err := os.Rename(evidence+".saved", evidence); err != nil {
							t.Fatal(err)
						}
					}
					report := f.bazelReport(id, base)
					if report.Observation != "no_live_candidates" || report.OutputBase != "retired_records_match" {
						t.Fatalf("did not find the wrapper's original output base: %+v", report)
					}
					result := f.refuse(f.task, "recheck", id, "--if-block", token, "--bazel-output-base", f.path("cache"))
					if report := f.refusedBazelReport(result, id, token); report.AtRecheck != "hint_mismatch" ||
						report.OutputBase != "hint_mismatch" || report.Observation != "no_live_candidates" {
						t.Fatalf("refusal report dropped the location used by recheck: %+v", report)
					}
					f.ok(f.task, "recheck", id, "--if-block", token)
					if exists(pidFile) || !f.recheckStatus().ReadyToEdit {
						t.Fatal("recheck restarted Bazel or failed to restore the checkout")
					}
				} else {
					f.refuse(f.task, "recover")
					f.checkLiveBazelReport(id, base, commit, token, server)
					check := []string{"recheck", id, "--if-block", token}
					f.refuse(f.task, append(check, "--bazel-output-base", base)...)
					f.holdBazelCommand(bazel, args, func() {
						report := f.refusedBazelReport(f.refuse(f.task, check...), id, token)
						if report.AtRecheck != "client_connected" || report.Observation == "live_records_match" {
							t.Fatalf("refused recheck missed a busy server: %+v", report)
						}
					})
					if f.job(id).RecheckToken != token || !alive(server) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
						t.Fatal("refusal changed the client block, server, checkout or pin")
					}
					f.ok(f.task, check...)
					if got := f.refuse(f.task, check...); strings.Contains(got.stderr, "at_recheck") {
						t.Fatal("an expired recheck included a report", got)
					}
					if !f.recheckStatus().ReadyToEdit {
						t.Fatal("pause or edit clearance lost")
					}
				}
				done, r := f.waitDone(id)
				if done.Outcome != "failed" || done.ExitCode == nil || *done.ExitCode != wantExit || done.Diagnostic == nil ||
					*done.Diagnostic != *job.Diagnostic || done.RecheckToken != "" || r.code != 1 {
					t.Fatalf("recheck changed the original failure: %s", r)
				}
			}
			f.waitRefReleased(id)
			if got := f.checkoutState(f.builder); got != before || f.recheckStatus().Builder.Health != "healthy" ||
				(survivor == "" && !alive(server)) || !strings.Contains(f.ok(f.task, "logs", id).stdout, "fixture test failed") {
				t.Fatalf("lost builder state, server or original test output: %+v", got)
			}
		})
	}
}
