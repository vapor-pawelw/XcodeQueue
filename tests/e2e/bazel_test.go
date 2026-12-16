//go:build darwin

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Use an absolute path to a local Bazel binary (no Bazelisk downloads).
// All servers, caches, Git repositories and gates belong to the fixture.
func localBazel(t *testing.T) string {
	t.Helper()
	bazel := os.Getenv("XQ_TEST_BAZEL")
	if bazel == "" {
		t.Skip("set XQ_TEST_BAZEL to a local macOS Bazel executable")
	}
	if !filepath.IsAbs(bazel) {
		t.Fatal("XQ_TEST_BAZEL must be absolute")
	}
	return bazel
}

// Released workers recorded a nested client only by its kernel command
// name. A symlink named bazel still exposes the actual file's name on
// Darwin. Only the upgrade fixtures need a conventional installation.
func legacyBazel(t *testing.T, path string) string {
	t.Helper()
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	if name := filepath.Base(actual); name == "bazel" || strings.HasPrefix(name, "bazel-") {
		return path
	}
	return copyBazel(t, actual, "bazel")
}

func copyBazel(t *testing.T, path, name string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("/bin/cp", "-L", path, dest).CombinedOutput(); err != nil {
		t.Fatalf("stage fixture client: %v: %s", err, out)
	}
	return dest
}

// Keep the real client present until a released worker has sampled it.
// Only this fixture owns the fresh output base. Closing the descriptor
// also releases the client if an assertion fails, without a helper process.
func (f *fixture) submitWithBazelSample(dir, base string, argv []string) string {
	f.t.Helper()
	if err := os.MkdirAll(base, 0700); err != nil {
		f.t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(base, "lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer lock.Close()
	fl := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Len: 1}
	if err := syscall.FcntlFlock(lock.Fd(), syscall.F_SETLK, &fl); err != nil {
		f.t.Fatal(err)
	}
	id, _ := f.submit(dir, nil, argv)
	path := filepath.Join(f.stateDir, "logs", f.storedJobID(id)+".daemons")
	f.eventually("released worker observed the Bazel client", func() (bool, string) {
		tools, err := os.ReadFile(path)
		return err == nil && strings.Contains("\n"+string(tools), "\nbazel\n"), string(tools)
	})
	return id
}

func installBazelWorkspace(f *fixture, script string) {
	t := f.t
	t.Helper()
	steve := filepath.Join(f.repo, "app", "steve")
	writeFile(t, steve, script)
	if err := os.Chmod(steve, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.repo, "MODULE.bazel"), "module(name=\"fixture\")\n")
	writeFile(t, filepath.Join(f.repo, "WORKSPACE"), "workspace(name=\"fixture\")\n")
	writeFile(t, filepath.Join(f.repo, "BUILD.bazel"), "")
	f.git(f.repo, "add", "-A")
	f.git(f.repo, "commit", "-qm", "fixture workspace")
	f.git(f.task, "merge", "--ff-only", "main")
}

func TestBazelIdleServer(t *testing.T) {
	executable := localBazel(t)
	for _, mode := range []string{"direct", "steve", "recheck", "draining", "draining-apple", "draining-relay", "no-idle-tasks", "expired", "failed", "cancelled", "upgrade", "replacement", "retired", "retired-wrapper"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			current := f.xq
			draining := strings.HasPrefix(mode, "draining")
			retired := mode == "retired" || mode == "retired-wrapper"
			upgrade := mode == "upgrade" || mode == "replacement" || retired
			bazel := executable
			if upgrade {
				bazel = legacyBazel(t, executable)
				f.xq = releasedBinary(t, "9cf4d1b")
			}
			// The wrapper waits for real Bazel. A second surviving process
			// forces the normal blocked path in the recovery test.
			installBazelWorkspace(f, `#!/bin/sh
set -eu
[ "$1" = focus ]
helper=$2
gate=$3
mode=$4
shift 4
if [ "$mode" = retired-wrapper ]; then
    exe=$1
    shift
    "$exe" --ignore_all_rc_files --output_user_root="$(dirname "$gate")/cache" --output_base="$(dirname "$gate")/output-base" --max_idle_secs=5 "$@"
    "$helper" "escape=$gate-helper" "await=$gate-helper.pid"
else
    "$@"
fi
case "$mode" in
    recheck|expired) "$helper" "escape=$gate" ;;
    draining|draining-relay|draining-apple)
        last=escape
        if [ "$mode" = draining-relay ]; then last=relay; fi
        if [ "$mode" = draining-apple ]; then last=apple-pipe; fi
        "$helper" "escape=$gate-one" "$last=$gate-two"
        "$helper" "onsignal=$gate.stopped" "touch=$gate.pid" "sleep=30s" &
        "$helper" "await=$gate.pid" "await=$gate-one.pid" "await=$gate-two.pid"
        ;;
    cancelled|warm) exec "$helper" "touch=$gate.pid" "await=$gate" ;;
    service)
        "$helper" "escape=$gate" "await=$gate.pid"
        "$helper" "onsignal=$gate.stopped" "touch=$gate.ready" "sleep=30s" &
        "$helper" "await=$gate.ready"
        ;;
    leftover|busy-leftover|upgrade|replacement|retired|retired-wrapper)
        "$helper" "onsignal=$gate.stopped" "touch=$gate.pid" "sleep=30s" &
        "$helper" "await=$gate.pid"
        if [ "$mode" = busy-leftover ]; then "$helper" "await=$gate"; fi
        ;;
    failed) exit 1 ;;
esac
echo 'generated workspace'
`)
			if mode == "recheck" || mode == "retired-wrapper" {
				f.initPool()
			} else {
				f.initQueue(f.repo)
			}
			before := f.checkoutState(f.builder)
			commit := f.commit(f.task, "app/VERSION", "focus\n", "focus")
			base := f.path("output-base")
			args := []string{"--ignore_all_rc_files", "--output_user_root=" + f.path("cache"), "--output_base=" + base}
			switch mode {
			case "retired", "retired-wrapper":
				args = append(args, "--max_idle_secs=5")
			case "expired":
				// An unrelated survivor keeps the block until the server expires.
				// Keep the JVM alive longer than the bounded helper wait.
				args = append(args, "--max_idle_secs=18", "--noidle_server_tasks")
			case "no-idle-tasks":
				// There is no idle executor to observe. A fresh client with
				// default startup flags would replace this server.
				args = append(args, "--max_idle_secs=60", "--noidle_server_tasks", "--host_jvm_args=-Dxq.fixture=custom")
			default:
				args = append(args, "--max_idle_secs=60")
			}
			pidFile := filepath.Join(base, "server", "server.pid.txt")
			stopAfterTest := func(pid string, options []string) {
				t.Cleanup(func() {
					if exists(pid) {
						if x := f.runBinary(f.builder, nil, bazel, append(options, "shutdown")...); x.code != 0 {
							t.Errorf("stop fixture server: %s", x)
						}
					}
				})
			}
			stopAfterTest(pidFile, args)
			argv := append([]string{bazel}, args...)
			if mode == "retired-wrapper" {
				argv = []string{bazel} // The wrapper hides both directory flags from XQ.
			}
			argv = append(argv, "info", "--nofetch", "workspace")
			var release string
			if mode == "recheck" || draining || mode == "expired" || mode == "cancelled" || upgrade {
				release = f.releasePath("extra")
			}
			var retiredHelper string
			if mode == "retired-wrapper" {
				retiredHelper = f.releasePath("extra-helper")
			}
			var successor string
			if mode == "draining-relay" {
				successor = f.releasePath("extra-two.next")
			}
			var lastHelper *os.File
			if mode == "draining-apple" {
				lastHelper = f.holdAppleHelper(release + "-two")
			}
			if mode != "direct" {
				argv = append([]string{"./steve", "focus", fixtureBinary, release, mode}, argv...)
			}
			subdir := filepath.Join(f.task, "app")
			var id string
			if upgrade {
				id = f.submitWithBazelSample(subdir, base, argv)
			} else {
				id, _ = f.submit(subdir, nil, argv)
			}
			if mode == "cancelled" {
				f.awaitFile(release + ".pid")
				f.ok(f.task, "cancel", id)
			}
			if draining {
				f.checkDrainingHelpers(id, release, commit, pidFile, lastHelper)
			}
			job, result := f.waitDone(id)
			server := pidFrom(t, pidFile)
			switch mode {
			case "cancelled":
				f.refuse(f.task, "recover")
				if job.Outcome != "cancelled" || job.RecheckToken != "" || !alive(server) ||
					f.jobRef(id) != commit || f.recheckStatus().Builder.Health != "blocked" {
					t.Fatalf("interrupted client was treated as successful: %s", result)
				}
				return
			case "failed":
				if job.Outcome != "failed" || job.ExitCode == nil || *job.ExitCode != 1 {
					t.Fatalf("failed client lost its outcome: %s", result)
				}
			default:
				if job.Outcome != "succeeded" {
					t.Fatalf("Bazel failed: %s", result)
				}
			}
			switch mode {
			case "draining-relay":
				f.awaitFile(successor + ".pid")
				child := pidFrom(t, successor+".pid")
				if job.Diagnostic == nil || !strings.Contains(job.Diagnostic.Message, "[bazel:processes_changed]") ||
					job.RecheckToken == "" || !alive(child) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
					t.Fatalf("new process did not keep its builder blocked: %s", result)
				}
				check := []string{"recheck", id, "--if-block", job.RecheckToken}
				f.refuse(f.task, check...)
				f.release(successor)
				f.eventually("new helper exited", func() (bool, string) { return !alive(child), "child still active" })
				f.ok(f.task, check...)
			case "upgrade", "replacement", "retired", "retired-wrapper":
				// Old workers classified cleanup of the helper as an
				// interrupted tool even when the command succeeded.
				if job.Diagnostic == nil || job.Diagnostic.Code != "tool_activity_unverified" ||
					job.RecheckToken != "" || !exists(release+".stopped") || f.jobRef(id) != commit {
					t.Fatalf("released worker did not reproduce the blocked success: %s", result)
				}
				f.waitWorkerExit()
				f.xq = current
				f.ok(f.task, "pause")
				token := f.job(id).RecheckToken
				if token == "" || !strings.Contains(f.ok(f.task, "status", id).stdout, "--if-block "+token) {
					t.Fatal("upgrade did not offer to recheck the original successful job")
				}
				if retired {
					f.checkRetiredBazel(id, token, base, commit, server, retiredHelper, false)
					break
				}
				check := []string{"recheck", id, "--if-block", token}
				if mode == "replacement" {
					// A later JVM, even in the same workspace and output base,
					// cannot establish what happened to the previous client.
					if r := f.runBinary(f.builder, nil, bazel, append(args, "shutdown")...); r.code != 0 {
						t.Fatal(r)
					}
					f.eventually("original fixture JVM exited", func() (bool, string) {
						return !alive(server), "original JVM still live"
					})
					f.refuse(f.task, check...)
					if r := f.runBinary(f.builder, nil, bazel, append(args, "info", "--nofetch", "workspace")...); r.code != 0 {
						t.Fatal(r)
					}
					replacement := pidFrom(t, pidFile)
					if got := f.bazelReport(id, base, "--probe-idle"); got.Observation != "replacement_server" || got.IdleProbe != "not_attempted" {
						t.Fatal("diagnostic accepted a replacement server", got)
					}
					f.refuse(f.task, check...)
					if replacement == server || !alive(replacement) || f.jobRef(id) != commit ||
						f.checkoutState(f.builder).Head != commit || f.job(id).RecheckToken != token {
						t.Fatal("a missing or replacement JVM cleared the original block")
					}
					return
				}
				f.holdBazelCommand(bazel, args, func() {
					f.refuse(f.task, check...)
					if f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit || f.recheckStatus().ReadyToEdit {
						t.Fatal("upgrade restored a builder while its server was busy")
					}
				})
				f.ok(f.task, check...)
				f.refuse(f.task, check...)
				if q := f.recheckStatus(); !q.Paused || !q.ReadyToEdit || f.job(id).RecheckToken != "" || !alive(server) {
					t.Fatal("recheck failed to preserve the pause and idle server, or left the old token valid")
				}
				f.ok(f.task, "resume")
			case "expired":
				if job.RecheckToken == "" || job.Diagnostic == nil || job.Diagnostic.Code != "escaped_processes" {
					t.Fatalf("server lacking idle evidence was accepted: %s", result)
				}
				recheck := []string{"recheck", id, "--if-block", job.RecheckToken}
				f.refuse(f.repo, recheck...)
				if !alive(server) || f.jobRef(id) != commit {
					t.Fatal("unverified server was killed or its pin was lost")
				}
				f.release(release)
				f.eventually("server's own idle timeout", func() (bool, string) { return !alive(server), "Bazel still live" })
				f.ok(f.task, recheck...)
			case "recheck":
				f.awaitFile(release + ".pid")
				f.waitWorkerExit()
				child := pidFrom(t, release+".pid")
				if job.RecheckToken == "" || f.jobRef(id) != commit {
					t.Fatalf("extra helper did not hold checkout: %s", result)
				}
				recheck := []string{"recheck", id, "--if-block", job.RecheckToken}
				if report := f.bazelReport(id, base); report.AtExit != "marked_non_java" || report.Observation != "marked_non_java" || len(report.Candidates) != 2 || len(report.LogSurvivors) != 2 {
					t.Fatalf("did not distinguish a surviving helper from its server: %+v", report)
				}
				if got := f.bazelReport(id, base, "--probe-idle"); got.IdleProbe != "not_attempted" {
					t.Fatal("probed despite a surviving helper", got)
				}
				if got := f.refuse(f.repo, recheck...); !strings.Contains(got.stderr, "[bazel:marked_non_java]") {
					t.Fatal("live survivor hid the failed check", got)
				}
				f.release(release)
				f.eventually("helper stopped", func() (bool, string) { return !alive(child), "helper still alive" })

				// Command-line and PID records still agree, but a missing
				// command endpoint must prevent clearance of the live server.
				info := filepath.Join(base, "server", "server_info.rawproto")
				if err := os.Rename(info, info+".away"); err != nil {
					t.Fatal(err)
				}
				if report := f.bazelReport(id, base); report.AtExit != "marked_non_java" || report.Observation != "server_info_file" {
					t.Fatalf("lost initial or current observation: %+v", report)
				}
				got := f.refuse(f.task, recheck...)
				if !strings.Contains(got.stderr, "[bazel:server_info_file]") {
					t.Fatal("missing server record hid the failed check", got)
				}
				if r := f.refusedBazelReport(got, id, job.RecheckToken); r.AtExit != "marked_non_java" ||
					r.AtRecheck != "server_info_file" || r.Observation != "server_info_file" {
					t.Fatal("refusal lost the original or current observation", r)
				}
				if err := os.Rename(info+".away", info); err != nil {
					t.Fatal(err)
				}
				if !alive(server) || f.jobRef(id) != commit || f.job(id).RecheckToken != job.RecheckToken {
					t.Fatal("an incomplete server record cleared a live JVM or lost the recovery evidence")
				}

				if report := f.bazelReport(id, base); report.Observation != "live_records_match" || len(report.Candidates) != 1 {
					t.Fatalf("server records should now agree: %+v", report)
				}
				f.checkLiveBazelReport(id, base, commit, job.RecheckToken, server)
				// Run an independent command on the exact same server. It is
				// deliberately outside the submitted process group and has no
				// job marker. The server must not count as idle until it ends.
				f.holdBazelCommand(bazel, args, func() {
					if report := f.bazelReport(id, base); report.Observation != "client_connected" && report.Observation != "client_present" {
						t.Fatalf("missed busy client: %+v", report)
					}
					if got := f.bazelReport(id, base, "--probe-idle"); got.IdleProbe != "not_attempted" {
						t.Fatal("probed while the server was busy", got)
					}
					f.refuse(f.repo, recheck...)
					f.refuse(f.repo, "recover")
					if !alive(server) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit || !f.poolStatus().DispatchHeld {
						t.Fatal("busy server lost its block")
					}
				})
				// A second output base in the same workspace has no job
				// marker. Both servers must be verified idle together.
				peerBase := f.path("other-output-base")
				peer := append([]string(nil), args...)
				peer[2] = "--output_base=" + peerBase
				peerPID := filepath.Join(peerBase, "server", "server.pid.txt")
				stopAfterTest(peerPID, peer)
				if r := f.runBinary(f.builder, nil, bazel, append(peer, "info", "--nofetch", "workspace")...); r.code != 0 {
					t.Fatal(r)
				}
				f.holdBazelCommand(bazel, peer, func() { f.refuse(f.repo, recheck...) })
				f.ok(f.task, recheck...)
				if !alive(pidFrom(t, peerPID)) {
					t.Fatal("recheck stopped an independent server")
				}
			default:
				if job.Diagnostic != nil || job.RecheckToken != "" || !strings.Contains(f.ok(f.repo, "logs", id).stdout, "verified idle Bazel server") {
					t.Fatalf("idle server not verified: %s", result)
				}
			}
			f.waitRefReleased(id)
			if got := f.checkoutState(f.builder); got.Head != before.Head || got.Branch != before.Branch || f.recheckStatus().Builder.Health != "healthy" {
				t.Fatalf("unrestored builder: %+v", got)
			}
			if mode == "expired" || retired {
				return
			}
			next, _ := f.submit(subdir, nil, append([]string{bazel}, append(args, "info", "--nofetch", "server_pid")...))
			f.waitDone(next)
			if text := f.ok(f.task, "logs", next).stdout; !strings.Contains(text, fmt.Sprint(server)) ||
				!strings.Contains(text, "verified idle Bazel server") || pidFrom(t, pidFile) != server || !alive(server) {
				t.Fatalf("expected warm server %d, got %q", server, text)
			}
			f.waitRefReleased(next)
			if mode == "failed" {
				// A warm query can complete between daemon samples. A build
				// failure must still preserve the real exit status and release
				// the checkout only after verifying the server.
				failed, _ := f.submit(subdir, nil, argv)
				done, r := f.waitDone(failed)
				if done.Outcome != "failed" || done.ExitCode == nil || *done.ExitCode != 1 ||
					done.RecheckToken != "" || f.recheckStatus().Builder.Health != "healthy" {
					t.Fatalf("warm failure mishandled: %s", r)
				}
				f.waitRefReleased(failed)
			}
			if mode == "steve" {
				// The warm JVM carries the first job's marker. A successful
				// wrapper exit does not prove that the workspace is free.
				gate := f.releasePath("warm")
				argv[3], argv[4] = gate, "warm"
				third, _ := f.submit(subdir, nil, argv)
				f.awaitFile(gate + ".pid")
				var token string
				f.holdBazelCommand(bazel, args, func() {
					f.release(gate)
					done, r := f.waitDone(third)
					token = done.RecheckToken
					if done.Outcome != "succeeded" || token == "" || f.jobRef(third) != commit ||
						f.checkoutState(f.builder).Head != commit || f.recheckStatus().Builder.Health != "blocked" {
						t.Fatalf("restored a checkout with a busy warm server: %s", r)
					}
					f.refuse(f.task, "recheck", third, "--if-block", token)
				})
				f.ok(f.task, "recheck", third, "--if-block", token)
				f.waitRefReleased(third)
				if got := f.checkoutState(f.builder); got != before || !alive(server) {
					t.Fatalf("warm server was lost or checkout not restored: %+v", got)
				}

				f.checkWarmBazelHelpers(bazel, args, argv, server, commit, before)
			}
		})
	}
}

// The original server reaches its idle timeout, sometimes after an earlier
// refusal. Only the original job may release the slot.
func (f *fixture) checkRetiredBazel(id, token, base, commit string, server int, wrapperHelper string, useSearchRoot bool) {
	t := f.t
	t.Helper()
	pidFile := filepath.Join(base, "server", "server.pid.txt")
	check := []string{"recheck", id, "--if-block", token}
	hiddenBase := wrapperHelper != ""
	if hiddenBase {
		// A refused live check and a later retired-server check refer to
		// the same block. Keep the helper alive through the first attempt.
		child := pidFrom(t, wrapperHelper+".pid")
		if got := f.refuse(f.task, check...); !strings.Contains(got.stderr, "[bazel:marked_non_java]") {
			t.Fatalf("unexpected live refusal: %s", got)
		}
		f.release(wrapperHelper)
		f.eventually("helper exited", func() (bool, string) { return !alive(child), "helper still active" })
		if report := f.bazelReport(id, base); report.Observation != "live_records_match" {
			t.Fatalf("expected the original live server after helper exit: %+v", report)
		}
		if got := f.ok(f.task, "doctor", "--bazel", id, "--bazel-output-base", base); strings.Contains(got.stdout, "--if-block") {
			t.Fatal("offered a retired-server check while the JVM was live")
		}
		// Passing a known output base must never waive a live server check.
		f.refuse(f.task, append(check, "--bazel-output-base", base)...)
		if !alive(server) || f.job(id).RecheckToken != token || f.jobRef(id) != commit {
			t.Fatal("live refusal changed the server, block or pin")
		}
	}
	f.eventually("original fixture JVM exited on its own", func() (bool, string) {
		return !alive(server) && !exists(pidFile), "server still live"
	})
	var hint []string
	if hiddenBase {
		if report := f.bazelReport(id, base); report.OutputBase != "output_base_not_found" {
			t.Fatalf("hidden base should not be guessed: %+v", report)
		}
		hint = []string{"--bazel-output-base", base}
		if useSearchRoot {
			hint = []string{"--bazel-search-root", filepath.Dir(base)}
			if got := f.bazelReport(id, base, "--bazel-search-root", f.path("cache")); got.OutputBase != "output_base_not_found" {
				t.Fatal("searched outside the specified root", got)
			}
			f.refuse(f.task, append(check, "--bazel-search-root", f.path("cache"))...)
		}
	}
	report := f.bazelReport(id, base, hint...)
	if report.Observation != "no_live_candidates" || report.OutputBase != "retired_records_match" ||
		!report.LaunchMatches || !report.ClientRecorded {
		t.Fatalf("retired server was not recognized: %+v", report)
	}
	if got := f.bazelReport(id, base, "--probe-idle"); got.IdleProbe != "not_attempted" || exists(pidFile) {
		t.Fatal("probed a retired server", got)
	}
	f.refuse(f.task, "recover")
	f.refuse(f.task, "recheck", id, "--if-block", "old-"+token)
	f.refuse(f.task, append(check, "--bazel-output-base", f.path("cache"))...)
	if hiddenBase {
		f.refuse(f.task, check...)
		check = append(check, hint...)
		got := f.ok(f.task, "doctor", "--bazel", id, hint[0], hint[1])
		if !strings.Contains(got.stdout, "xq recheck "+id+" --if-block TOKEN "+hint[0]+" PATH") ||
			strings.Contains(got.stdout, token) || strings.Contains(got.stdout, hint[1]) {
			t.Fatal("expected a redacted retired-server hint for this job", got)
		}
	}
	record := filepath.Join(base, "server", "cmdline")
	if err := os.Rename(record, record+".away"); err != nil {
		t.Fatal(err)
	}
	f.refuse(f.task, check...)
	if f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit || f.job(id).RecheckToken != token {
		t.Fatal("incomplete records lost the recovery block or the staged checkout")
	}
	if err := os.Rename(record+".away", record); err != nil {
		t.Fatal(err)
	}
	ran := f.path("ran")
	due, _ := f.submit(f.task, []string{"--wait-timeout=500ms"}, fixtureArgv("touch="+ran))
	if done, r := f.waitDone(due); done.Outcome != "timed_out" || done.Diagnostic == nil || done.Diagnostic.Code != "wait_timeout" {
		t.Fatalf("blocked queue missed the waiting deadline: %s", r)
	}
	order := f.path("order")
	next, _ := f.submit(f.task, []string{"--wait-timeout=1m"}, fixtureArgv("order="+order, "begin=successor"))
	f.ok(f.task, check...)
	f.refuse(f.task, check...)
	if q := f.recheckStatus(); !q.Paused || !q.ReadyToEdit || f.job(id).RecheckToken != "" || exists(pidFile) {
		t.Fatal("recheck changed pause, left a reusable token, or started a new server")
	}
	f.waitRefReleased(id)
	f.ok(f.task, "resume")
	if done, r := f.waitDone(next); done.Outcome != "succeeded" || exists(ran) || strings.Count(readFile(t, order), "begin successor ") != 1 {
		t.Fatalf("wrong dispatch after idle server exit: %s", r)
	}
}

// The wrapper finishes successfully but leaves an unrelated member in
// the job group. Stopping that member used to skip the idle-server probe
// and permanently block the next job.
func (f *fixture) checkWarmBazelHelpers(bazel string, args, argv []string, server int, commit string, before checkout) {
	f.t.Helper()
	// Complete an independent command during the single automatic retry.
	// The original worker must keep ownership until the same JVM answers.
	retry := f.releasePath("transient")
	argv[3], argv[4] = retry, "warm"
	ref, _ := f.submit(filepath.Join(f.task, "app"), nil, argv)
	f.awaitFile(retry + ".pid")
	log := filepath.Join(f.stateDir, "logs", f.storedJobID(ref)+".log")
	f.holdBazelCommand(bazel, args, func() {
		f.release(retry)
		f.eventually("observed busy Bazel client", func() (bool, string) {
			text := readFile(f.t, log)
			return strings.Contains(text, "[xq] Bazel is busy"), text
		})
	})
	if job, r := f.waitDone(ref); job.Outcome != "succeeded" || job.Diagnostic != nil ||
		!alive(server) || strings.Count(readFile(f.t, log), "[xq] Bazel is busy") != 1 {
		f.t.Fatalf("transient client was not resolved on the same JVM: %s\n%s", r, readFile(f.t, log))
	}
	f.waitRefReleased(ref)
	for _, kind := range []string{"leftover", "busy-leftover"} {
		gate := f.releasePath(kind)
		argv[3], argv[4] = gate, kind
		id, _ := f.submit(filepath.Join(f.task, "app"), nil, argv)
		f.awaitFile(gate + ".pid")
		pid := pidFrom(f.t, gate+".pid")
		var job jobStatus
		finish := func() {
			f.release(gate)
			var r result
			job, r = f.waitDone(id)
			if job.Outcome != "succeeded" || job.ExitCode == nil || *job.ExitCode != 0 ||
				!exists(gate+".stopped") || alive(pid) || !alive(server) {
				f.t.Fatalf("expected a successful client and a stopped helper: %s", r)
			}
		}
		if kind == "leftover" {
			finish()
			if job.Diagnostic != nil || job.RecheckToken != "" {
				f.t.Fatalf("cleanup of a helper hid the idle Bazel server: %+v\n%s", job.Diagnostic, f.ok(f.task, "logs", id).stdout)
			}
		} else {
			f.holdBazelCommand(bazel, args, func() {
				finish()
				if job.RecheckToken == "" || job.Diagnostic == nil || job.Diagnostic.Code != "tool_activity_unverified" ||
					f.recheckStatus().Builder.Health != "blocked" || f.jobRef(id) != commit {
					f.t.Fatalf("busy server after helper cleanup should keep a recheckable block: %+v", job)
				}
				f.refuse(f.task, "recheck", id, "--if-block", job.RecheckToken)
				if f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
					f.t.Fatal("busy server lost its pin or checkout")
				}
			})
			f.ok(f.task, "recheck", id, "--if-block", job.RecheckToken)
		}
		f.waitRefReleased(id)
		if got := f.checkoutState(f.builder); got != before || !alive(server) || f.recheckStatus().Builder.Health != "healthy" {
			f.t.Fatalf("warm server was lost or checkout not restored after stopping a helper: %+v", got)
		}
	}
	// A service name is a diagnostic hint only. Even with a matched warm
	// JVM and a successful wrapper, require this detached process to exit.
	gate := f.releasePath("service")
	service := f.path("SWBBuildService")
	if out, err := exec.Command("/bin/cp", fixtureBinary, service).CombinedOutput(); err != nil {
		f.t.Fatalf("stage service fixture: %v: %s", err, out)
	}
	argv[2], argv[3], argv[4] = service, gate, "service"
	id, _ := f.submit(filepath.Join(f.task, "app"), nil, argv)
	job, _ := f.waitDone(id)
	f.waitWorkerExit()
	child := pidFrom(f.t, gate+".pid")
	check := []string{"recheck", id, "--if-block", job.RecheckToken}
	r := f.refusedBazelReport(f.refuse(f.task, check...), id, job.RecheckToken)
	if r.Block != "tool_activity_unverified" || r.AtExit != "marked_non_java" || r.AtRecheck != r.AtExit ||
		r.Observation != r.AtExit || r.Marked != 1 || len(r.LogSurvivors) != 1 || r.LogSurvivors[0] != "SWBBuildService" ||
		len(r.Candidates) != 2 || r.Candidates[0].Kind != "SWBBuildService" || !r.Candidates[0].ExitLogMatch ||
		r.Candidates[1].Started != "before_job" || r.Candidates[1].Check != "matched" || r.Candidates[1].ExitLogMatch ||
		!alive(child) || f.jobRef(id) != commit {
		f.t.Fatalf("unexpected warm server and helper report: %+v", r)
	}
	f.release(gate)
	f.eventually("service exited", func() (bool, string) { return !alive(child), "service still active" })
	f.ok(f.task, check...)
	f.waitRefReleased(id)
	if f.checkoutState(f.builder) != before || !alive(server) {
		f.t.Fatal("service exit lost the warm server or checkout")
	}
}

// A profile FIFO holds a real info command without fetching external
// modules. In this disposable output base only, use a second client to
// independently confirm Bazel's own command lock before testing XQ.
func (f *fixture) holdBazelCommand(bin string, args []string, check func()) {
	f.t.Helper()
	gate := f.path(fmt.Sprintf("profile-%d", time.Now().UnixNano()))
	if err := syscall.Mkfifo(gate, 0600); err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
	defer cancel()
	cmd := f.command(ctx, f.builder, nil, bin, append(args, "info", "--nofetch", "--profile="+gate, "workspace")...)
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	defer func() {
		// Release the server even when check fails. Never block opening an
		// unconnected FIFO on a failed launch.
		fd, err := syscall.Open(gate, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			cancel()
			cmd.Wait()
			f.t.Fatal(err)
		}
		defer syscall.Close(fd)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		var buf [32 << 10]byte
		for {
			select {
			case err := <-done:
				if err != nil {
					f.t.Errorf("fixture info: %v", err)
				}
				return
			default:
				// Darwin's FIFOs do not support os.File deadlines. Keep
				// the read nonblocking even if Bazel leaves a writer open.
				n, err := syscall.Read(fd, buf[:])
				if err != nil && err != syscall.EAGAIN && err != syscall.EINTR {
					cancel()
					<-done
					f.t.Fatal(err)
				}
				if n <= 0 {
					time.Sleep(10 * time.Millisecond)
				}
			}
		}
	}()
	want := fmt.Sprintf("pid=%d", cmd.Process.Pid)
	f.eventually("Bazel command lock", func() (bool, string) {
		r := f.runBinary(f.builder, nil, bin, append(args, "--noblock_for_lock", "info", "--nofetch", "workspace")...)
		return r.code == 9 && strings.Contains(r.stderr, want), r.String()
	})
	check()
}

// A wrapper which normally overrides --output_base can keep a warm JVM per
// slot even across a single-builder upgrade. No Bazel startup flags or working
// directory are supplied by the supervisor during the actual verification.
func TestBazelBuilderPool(t *testing.T) {
	bazel := localBazel(t)
	f := newFixture(t)
	f.env = append(f.env, "XQ_BAZEL_OUTPUT_BASE="+f.path("inherited"))
	installBazelWorkspace(f, `#!/bin/sh
set -eu
[ "$1" = focus ]
exe=$2
result=$3
helper=$4
gate=$5
shift 5
pid=$("$exe" "$@" --output_base="$XQ_BAZEL_OUTPUT_BASE" info --nofetch server_pid)
printf '%s\n%s\n' "$XQ_BAZEL_OUTPUT_BASE" "$pid" > "$result.tmp"
mv "$result.tmp" "$result"
if [ -n "$gate" ]; then exec "$helper" "await=$gate"; fi
`)
	f.initQueue(f.repo)
	opts := []string{"--ignore_all_rc_files", "--output_user_root=" + f.path("cache"), "--max_idle_secs=60", "--noidle_server_tasks", "--host_jvm_args=-Dxq.fixture=slots"}
	submit := func(result, gate string, flags ...string) string {
		id, _ := f.submit(filepath.Join(f.task, "app"), flags,
			append([]string{"./steve", "focus", bazel, f.path(result), fixtureBinary, gate}, opts...))
		return id
	}
	base := func(slot string) string { return filepath.Join(f.stateDir, "bazel", slot) }
	pidFile := func(slot string) string { return filepath.Join(base(slot), "server", "server.pid.txt") }
	stop := func(slot, builder string) {
		t.Cleanup(func() {
			if exists(pidFile(slot)) {
				if r := f.runBinary(builder, nil, bazel, append(opts, "--output_base="+base(slot), "shutdown")...); r.code != 0 {
					t.Errorf("shutdown fixture server: %s", r)
				}
			}
		})
	}
	check := func(id string) {
		job, r := f.waitDone(id)
		if job.Outcome != "succeeded" || job.Diagnostic != nil || job.RecheckToken != "" {
			t.Fatalf("slot did not return to idle: %s\n%s", r, f.ok(f.task, "logs", id).stdout)
		}
		f.waitRefReleased(id)
	}
	server := func(slot, result string) int {
		pid := pidFrom(t, pidFile(slot))
		if !alive(pid) || readFile(t, f.path(result)) != fmt.Sprintf("%s\n%d\n", base(slot), pid) {
			t.Fatalf("expected live Bazel server %d on %s for %s", pid, slot, result)
		}
		return pid
	}
	stop("slot-1", f.builder)
	check(submit("first", ""))
	first := server("slot-1", "first")
	f.waitWorkerExit()
	f.ok(f.repo, "pause")
	f.initPool("--if-paused-single")
	stop("slot-2", f.poolStatus().Builders[1].Path)
	gate := f.releasePath("slots")
	t.Cleanup(func() { f.release(gate) })
	a, b := submit("a", gate, "--isolated"), submit("b", gate, "--isolated")
	f.ok(f.repo, "resume")
	f.awaitFile(f.path("a"))
	f.awaitFile(f.path("b"))
	if len(f.poolStatus().ActiveJobIDs) != 2 || server("slot-1", "a") != first || server("slot-2", "b") == first {
		t.Fatal("expected overlap, an unchanged primary JVM and a distinct secondary JVM")
	}
	f.release(gate)
	check(a)
	check(b)
	f.ok(f.repo, "pause")
	if !f.poolStatus().ReadyToEdit || exists(f.path("inherited")) {
		t.Fatal("pool is still blocked or used the inherited output base")
	}
	if preview := f.ok(f.repo, "clean", "--json"); strings.Contains(preview.stdout, base("slot-1")) || strings.Contains(preview.stdout, base("slot-2")) {
		t.Fatal("slot caches appeared in the cleanup inventory")
	}
	server("slot-1", "a")
	server("slot-2", "b")
}

// The wrapper exited successfully. One group member needed a signal,
// and two additional job processes are finishing outside that group.
// Neither their disappearance nor an idle JVM alone authorizes restoration.
func (f *fixture) checkDrainingHelpers(id, release, commit, pidFile string, pipe *os.File) {
	t := f.t
	t.Helper()
	one, two := f.releasePath("extra-one"), release+"-two"
	if pipe == nil {
		two = f.releasePath("extra-two")
	}
	f.awaitFile(release + ".stopped")
	server := pidFrom(t, pidFile)
	first, last := pidFrom(t, one+".pid"), pidFrom(t, two+".pid")
	f.eventually("worker noticed detached helpers", func() (bool, string) {
		log := f.ok(f.task, "logs", id).stdout
		if strings.Contains(log, "Bazel completion check:") {
			t.Fatalf("premature refusal: %s", log)
		}
		return strings.Contains(log, "waiting for 2 additional job processes"), log
	})
	f.release(one)
	f.eventually("first helper exited", func() (bool, string) {
		return !alive(first), "first helper still active"
	})
	if !alive(last) || !alive(server) || f.job(id).Outcome != "" || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
		t.Fatal("builder released, blocked, or signalled a survivor while the second helper was still active")
	}
	if pipe == nil {
		f.release(two)
	} else if err := pipe.Close(); err != nil {
		t.Fatal(err)
	}
	f.eventually("second helper exited", func() (bool, string) {
		return !alive(last), "second helper still active"
	})
	if !alive(server) || pidFrom(t, pidFile) != server {
		t.Fatal("original Bazel server disappeared")
	}
}
