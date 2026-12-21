//go:build darwin

package process

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"xcodequeue/internal/ports"
)

// The command stays alive until its stdin reaches EOF. Keep kernel birth
// times on opposite sides of the simulated exit without timing sleeps.
func fixtureClient(t *testing.T, dir string) (procInfo, func()) {
	t.Helper()
	cmd := exec.Command("/bin/cat")
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		if cmd.ProcessState != nil {
			return
		}
		if err := in.Close(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(stop)
	p, err := readProc(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return p, stop
}

func TestBazelReceiptWhileLeaderReserved(t *testing.T) {
	c, base, _ := retiredFixture(t)
	server, _ := fixtureClient(t, c.spec.BuilderRoot)
	leader := exec.Command("/bin/sh", "-c", `printf 'pid=%s\nowner=client\ncwd=%s\n' "$$" "$PWD" >"$1"`,
		"client", filepath.Join(base, "lock"))
	leader.Dir = c.spec.Directory
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	defer leader.Wait()
	pid := leader.Process.Pid
	if err := waitExit(pid); err != nil {
		t.Fatal(err)
	}
	exit := time.Now().UTC()
	p, err := readProc(pid)
	if err != nil || !p.Zombie {
		t.Fatalf("expected the unreaped leader: %+v, %v", p, err)
	}
	location, ok := identifyBazelBase(base, p.Start)
	if !ok {
		t.Fatal("no fixture base")
	}
	h := handle{start: p.Start, exitedAt: &exit}
	h.identity.PID = pid
	if got := h.captureBazelServer(location, server); got.ClientPID != pid {
		t.Fatal("lost direct client's evidence before reap")
	}
	h.identity.PID = server.PID
	if got := h.captureBazelServer(location, server); got != (bazelServerRecord{}) {
		t.Fatal("accepted a different unreaped process as the leader")
	}
}

func TestRetiredServerAfterClientRecordChange(t *testing.T) {
	for _, test := range []struct {
		name, reason string
	}{
		{"original-worker", "retired_records_match"},
		{"old-worker", "retired_records_match"},
		{"unchanged-client", "retired_records_match"},
		{"in-window-contradiction", "worker_record_unconfirmed"},
		{"missing-record-even-with-exact-hint", "later_or_stale_client"},
		{"new-record-incomplete", "worker_record_unconfirmed"},
		{"old-record-not-finalized", "worker_record_unconfirmed"},
		{"old-record-rewritten", "worker_record_unconfirmed"},
		{"same-client", "worker_record_unconfirmed"},
		{"live-later-client", "client_unconfirmed"},
		{"live-original-server", "retired_server_changed"},
		{"wrong-cwd", "client_unconfirmed"},
		{"invalid-later-client", "client_unconfirmed"},
		{"later-than-shutdown", "retired_server_changed"},
		{"different-directory", "worker_record_unconfirmed"},
		{"different-command", "worker_record_unconfirmed"},
		{"rewritten-command", "retired_server_changed"},
		{"live-record", "server_files_present"},
		{"unknown-version", "location_record_unreadable"},
		{"missing-original-launch", "client_evidence"},
		{"missing-original-tools", "client_evidence"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, base, since := retiredFixture(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			base, err := filepath.EvalSymlinks(base)
			check(err)
			c.spec.BazelOutputBase = ""
			server := filepath.Join(base, "server")
			command := filepath.Join(server, "cmdline")
			lock := filepath.Join(base, "lock")
			path, err := bazelLocationPath(c.spec.Log)
			check(err)
			identity := func(name string) bazelFileStamp {
				info, err := os.Stat(name)
				check(err)
				stamp, ok := bazelStamp(info)
				if !ok {
					t.Fatal("no fixture identity")
				}
				return stamp
			}
			old, stopOld := fixtureClient(t, "")
			exit := c.spec.ClientExit
			exit.At = time.Now().UTC()
			record, ok := identifyBazelBase(base, since)
			if !ok {
				t.Fatal("no fixture base")
			}
			if test.name != "old-worker" && test.name != "old-record-not-finalized" && test.name != "old-record-rewritten" {
				record.Version = 1
				record.Server = bazelServerRecord{PID: old.PID, Start: old.Start.String(),
					Directory: identity(server).id, Cmdline: identity(command).id,
					ClientPID: c.leader.PID, ClientAt: identity(lock).modified}
			}
			switch test.name {
			case "different-directory":
				record.Server.Directory.Inode++
			case "different-command":
				record.Server.Cmdline.Inode++
			case "new-record-incomplete":
				record.Server = bazelServerRecord{}
			case "unknown-version":
				record.Version++
			}
			data, err := json.Marshal(record)
			check(err)
			if test.name == "missing-record-even-with-exact-hint" {
				exit.Recheck.OutputBase = base
			} else {
				check(writeJobEvidence(path, data))
			}
			finished := time.Now().UTC()
			exit.FinishedAt = &finished
			if test.name != "live-original-server" {
				stopOld()
			}
			latest, stopLatest := fixtureClient(t, "")
			if test.name != "live-later-client" {
				stopLatest()
			}
			cwd, pid := c.spec.Directory, latest.PID
			switch test.name {
			case "old-record-rewritten":
				check(writeJobEvidence(path, data))
			case "wrong-cwd":
				cwd = t.TempDir()
			case "same-client":
				pid = record.Server.ClientPID
			case "rewritten-command":
				raw, err := os.ReadFile(command)
				check(err)
				check(os.WriteFile(command, raw, 0600))
				check(os.Chtimes(command, exit.At, exit.At))
			case "missing-original-tools":
				p, err := evidencePath(c.spec.Log)
				check(err)
				check(os.Remove(p))
			case "missing-original-launch":
				c.leader.PID++
			}
			client := fmt.Sprintf("pid=%d\nowner=client\ncwd=%s\n", pid, cwd)
			if test.name == "invalid-later-client" {
				client = "incomplete"
			}
			inWindow := test.name == "unchanged-client" || test.name == "in-window-contradiction"
			if test.name != "unchanged-client" {
				check(os.WriteFile(lock, []byte(client), 0600))
			}
			if test.name == "in-window-contradiction" {
				check(os.Chtimes(lock, record.Server.ClientAt, record.Server.ClientAt))
			}
			if test.name == "old-record-not-finalized" {
				finished = time.Now().UTC()
			}
			if test.name == "later-than-shutdown" {
				check(os.Chtimes(server, finished, finished))
			} else {
				live := filepath.Join(server, "server.pid.txt")
				check(os.WriteFile(live, []byte("fixture"), 0600))
				if test.name != "live-record" {
					check(os.Remove(live))
				}
			}
			if bazelClientInWindow(base, c.spec.BuilderRoot, since, exit.At) != inWindow {
				t.Fatal("unexpected client discovery window")
			}
			report := New(Options{}).ObserveBazel(t.Context(), c.spec, *c.leader, checkNonJava.Error(), ports.BazelDiagnosticOptions{BazelLocation: exit.Recheck.BazelLocation})
			if report.OutputBase != test.reason {
				t.Fatalf("want %s, got %+v", test.reason, report)
			}
			err = checkRetiredBazel(t.Context(), c, since, func() error { return nil })
			if test.reason == "retired_records_match" {
				wantIssue := "after_exit"
				if inWindow {
					wantIssue = ""
				}
				if err != nil || exit.Recheck.StartupLock == nil || report.ClientRecordIssue != wantIssue {
					t.Fatalf("matching worker and server rejected: %v %+v", err, report)
				}
				check(exit.Recheck.StartupLock.Close())
			} else if bazelReason(err) != test.reason || exit.Recheck.StartupLock != nil {
				t.Fatalf("recheck and observation disagree: %v %+v", err, report)
			}
		})
	}
}

func TestRetiredBazelRescanRejectsRecordChanges(t *testing.T) {
	for _, name := range []string{"command", "lock", "receipt", "launch", "tools"} {
		t.Run(name, func(t *testing.T) {
			c, base, since := retiredFixture(t)
			base, err := filepath.EvalSymlinks(base)
			if err != nil {
				t.Fatal(err)
			}
			record, ok := identifyBazelBase(base, since)
			if !ok {
				t.Fatal("no fixture base")
			}
			loc, err := bazelLocationPath(c.spec.Log)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeJobEvidence(loc, data); err != nil {
				t.Fatal(err)
			}
			called := false
			err = checkRetiredBazel(t.Context(), c, since, func() error {
				called = true
				var path string
				switch name {
				case "launch":
					p, err := launchPath(c.spec.Log)
					if err != nil {
						t.Fatal(err)
					}
					return os.Remove(p)
				case "tools":
					p, err := evidencePath(c.spec.Log)
					if err != nil {
						t.Fatal(err)
					}
					return os.Remove(p)
				case "receipt":
					return writeJobEvidence(loc, data)
				case "command":
					path = filepath.Join(base, "server", "cmdline")
				case "lock":
					path = filepath.Join(base, "lock")
				}
				f, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				// Changing metadata without opening the process-wide lock.
				return os.Chmod(path, f.Mode().Perm()^0200)
			})
			if !called || err == nil || errors.Is(err, os.ErrPermission) || c.spec.ClientExit.Recheck.StartupLock != nil {
				t.Fatalf("record change was not verified: rescan=%v err=%v", called, err)
			}
		})
	}
}
