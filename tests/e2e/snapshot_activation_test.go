package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"xcodequeue/internal/model"
)

func TestConcurrentFirstSnapshotAdmission(t *testing.T) {
	for _, test := range []struct {
		name         string
		pool, paused bool
	}{
		{name: "single paused", paused: true},
		{name: "pool paused", pool: true, paused: true},
		{name: "single after HEAD"},
		{name: "pool after HEAD", pool: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			version := 1
			if test.pool {
				f.initPool()
				version = 2
			} else {
				f.initQueue(f.task)
			}
			history := 0
			if test.paused {
				f.ok(f.task, "pause")
			} else {
				// Keep the HEAD worker alive well past the upgrade's lock retry.
				head := f.runEnv(f.task, []string{"XQ_TEST_IDLE_TIMEOUT=20s"}, "run", "--", fixtureBinary, "say=head")
				if head.code != 0 {
					t.Fatal(head)
				}
				if job, _ := f.waitDone("job-1"); job.Outcome != "succeeded" {
					t.Fatalf("HEAD job: %+v", job)
				}
				f.waitRefReleased("job-1")
				history++
			}

			// Hold startup until all clients have captured and pinned against
			// the same old format. Hold claims so even fast jobs stay pinned.
			f.hold("claimed")
			gate, err := os.OpenFile(filepath.Join(f.stateDir, "worker-startup.lock"), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Close()
			if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), commandTimeout)
			defer cancel()
			releaseOther := f.releasePath("other")
			var clients [3]struct {
				cmd         *exec.Cmd
				out, stderr bytes.Buffer
			}
			for i, request := range []string{"shared", "other", "shared"} {
				args := []string{"run", "--snapshot", "--request-id", request, "--wait-timeout", "20s"}
				if test.pool {
					args = append(args, "--isolated")
				}
				args = append(args, "--", fixtureBinary, "say="+request)
				if test.pool && request == "other" {
					args = append(args, "await="+releaseOther)
				}
				c := &clients[i]
				c.cmd, err = f.startXQ(ctx, f.task, &c.out, &c.stderr, args...)
				if err != nil {
					t.Fatal(err)
				}
			}
			refs := func() []string {
				return strings.Fields(f.git(f.repo, "for-each-ref", "--format=%(refname)", "refs/xcodequeue/jobs"))
			}
			f.eventually("all pre-upgrade pins", func() (bool, string) {
				pins := refs()
				return len(pins) == len(clients), strings.Join(pins, " ")
			})
			assertStateVersion(t, f, version)
			if held, err := lockHeld(f.stateDir); err != nil || held == test.paused {
				t.Fatalf("worker before upgrade: held=%t, err=%v", held, err)
			}
			if err := gate.Close(); err != nil {
				t.Fatal(err)
			}
			var ids [3]string
			for i := range clients {
				c := &clients[i]
				if err := c.cmd.Wait(); err != nil {
					t.Errorf("client %d: %v\n%s", i, err, c.stderr.String())
				}
				ids[i] = strings.TrimSpace(c.out.String())
			}
			if ids[0] == "" || ids[1] == "" || ids[0] != ids[2] || ids[0] == ids[1] {
				t.Fatalf("expected one replay and two admissions: %q", ids)
			}
			assertStateVersion(t, f, 3)
			var q model.QueueStatus
			if err := json.Unmarshal([]byte(f.ok(f.task, "status", "--json").stdout), &q); err != nil {
				t.Fatal(err)
			}
			if pins := refs(); q.Paused != test.paused || len(q.Jobs) != history+2 || len(pins) != 2 {
				t.Fatalf("unexpected pause, history or pins: %+v, %v", q, pins)
			}
			if test.paused {
				for _, j := range q.Jobs {
					if j.Phase != model.PhaseQueued {
						t.Fatalf("dispatched while paused: %+v", j)
					}
				}
				f.ok(f.task, "resume")
			}
			if test.pool {
				f.eventually("both slots claimed", func() (bool, string) {
					active := f.poolStatus().ActiveJobIDs
					return len(active) == 2, strings.Join(active, " ")
				})
			} else {
				f.reached("claimed")
			}
			f.unhold("claimed")
			for _, id := range ids[:2] {
				if job, wait := f.waitDone(id); job.Outcome != "succeeded" {
					t.Fatalf("snapshot: %+v\n%s", job, wait)
				}
				f.waitRefReleased(id)
				if test.pool && id == ids[0] {
					// Exercise concurrent claims but verify each restore and
					// its pin release independently.
					f.release(releaseOther)
				}
			}
			if pins := refs(); len(pins) != 0 {
				t.Fatalf("leaked candidate refs: %v", pins)
			}
		})
	}
}
