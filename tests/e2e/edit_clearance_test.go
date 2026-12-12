package e2e

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

func TestEditClearanceRequiresIdleCheckout(t *testing.T) {
	for _, mode := range []string{"dedicated", "main", "pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			slots := 1
			switch mode {
			case "main":
				f.initQueue(f.task, "--use-main-worktree")
			case "pool":
				f.initPool()
				slots = model.PoolSize
			default:
				f.initQueue(f.task)
			}
			// Idle recovery must also check the lock before the queue is paused.
			releaseGit := f.holdCheckoutInGit(model.SlotID(slots - 1))
			defer releaseGit()
			f.refuse(f.task, "recover")
			releaseGit()

			f.ok(f.task, "pause")
			state := filepath.Join(f.stateDir, "state.json")
			registration := filepath.Join(f.stateDir, "registration.json")
			before, binding := readFile(t, state), readFile(t, registration)
			for i := range slots {
				slot := model.SlotID(i)
				release := f.holdCheckoutInGit(slot)
				defer release()
				status := f.ok(f.task, "status", "--history-limit=0", "--json")
				doctor := f.run(f.task, "doctor", "--json")
				recovery := f.run(f.task, "recover")
				for _, report := range []result{status, doctor} {
					var q struct {
						model.QueueStatus
						CheckoutVerified *bool `json:"checkout_verified"`
					}
					if err := json.Unmarshal([]byte(report.stdout), &q); err != nil {
						t.Fatal(err)
					}
					if !q.Paused || q.ReadyToEdit || q.Builder.Health == model.BuilderHealthy ||
						q.Builder.BlockReason == nil || q.Builder.BlockReason.Code != "checkout_activity_unverified" {
						t.Errorf("%s held without a lease: %s", slot, report)
					}
					if report.args[0] == "doctor" && (q.CheckoutVerified == nil || *q.CheckoutVerified) {
						t.Errorf("doctor verified a held checkout: %s", report)
					}
					if mode == "pool" && (len(q.Builders) != slots || q.Builders[i].CheckoutVerified ||
						q.Builders[i].BlockReason == nil || !q.Builders[1-i].CheckoutVerified) {
						t.Errorf("incorrect slot diagnostics for %s: %s", slot, report)
					}
				}
				if doctor.code != 1 || recovery.code != 1 || !strings.Contains(recovery.stderr, "checkout lock") ||
					!f.checkoutLockHeld(slot) {
					t.Errorf("Git still owns %s: doctor %s, recover %s", slot, doctor, recovery)
				}
				release()
				if out := f.ok(f.task, "doctor", "--json"); !strings.Contains(out.stdout, `"ready_to_edit":true`) {
					t.Fatalf("checkout not cleared after Git exited: %s", out)
				}
				f.ok(f.task, "recover")
			}
			if readFile(t, state) != before || readFile(t, registration) != binding {
				t.Fatal("idle diagnostics or recovery changed durable queue state")
			}
		})
	}
}

func TestEditClearanceIgnoresActiveGit(t *testing.T) {
	for _, mode := range []string{"dedicated", "pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			if mode == "pool" {
				f.initPool()
			} else {
				f.initQueue(f.repo)
			}
			entered, release, _ := f.holdGitFilter(f.builder)
			id, _ := f.submit(f.repo, nil, fixtureArgv("say=active"))
			f.awaitFile(entered)
			f.ok(f.task, "pause")
			if out := f.ok(f.task, "doctor", "--json"); !strings.Contains(out.stdout, `"ready_to_edit":false`) ||
				strings.Contains(out.stdout, "block_reason") {
				t.Fatalf("normal Git activity reported as a failure: %s", out)
			}
			f.ok(f.task, "recover")
			if !f.checkoutLockHeld("slot-1") {
				t.Fatal("lost the active job's checkout lock")
			}
			f.release(release)
			if job, _ := f.waitDone(id); job.Outcome != "succeeded" {
				t.Fatalf("active build did not finish: %+v", job)
			}
		})
	}
}
