package e2e

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuilderPoolSnapshotIntegration(t *testing.T) {
	t.Run("snapshot in an existing pool", func(t *testing.T) {
		f := newFixture(t)
		f.initPool()
		f.ok(f.task, "pause")
		assertStateVersion(t, f, 2)
		pool := f.poolStatus()
		before := f.queueRefs()
		for _, slot := range pool.Builders {
			refusal := f.refuse(slot.Path, "run", "--snapshot", "--", "/usr/bin/true")
			if !strings.Contains(refusal.stderr, "separate from the registered builder") {
				t.Fatalf("snapshot from %s: %s", slot.ID, refusal)
			}
		}
		if f.queueRefs() != before || len(f.poolStatus().Jobs) != 0 {
			t.Fatal("snapshot refused in a builder still changed the queue")
		}

		version := filepath.Join(f.task, "app", "VERSION")
		first, second := f.path("first.json"), f.path("second.json")
		release := f.releasePath("snapshots")
		opts := []string{"--snapshot", "--isolated"}
		args := func(record string) []string {
			return fixtureArgv("read=app/VERSION", "record="+record, "await="+release)
		}
		writeFile(t, version, "first edit\n")
		a, _ := f.submit(f.task, opts, args(first))
		writeFile(t, version, "second edit\n")
		b, _ := f.submit(f.task, opts, args(second))
		writeFile(t, version, "later edit\n")
		assertStateVersion(t, f, 3)
		f.ok(f.task, "resume")
		f.awaitFile(first)
		f.awaitFile(second)
		if ids := f.poolStatus().ActiveJobIDs; !slices.Equal(ids, []string{a, b}) {
			t.Fatalf("snapshot jobs did not overlap: %v", ids)
		}
		for i, path := range []string{first, second} {
			rec := f.record(path)
			want := []string{"first edit\n", "second edit\n"}[i]
			if rec.Cwd != pool.Builders[i].Path || rec.Reads["app/VERSION"] != want {
				t.Fatalf("unexpected slot or snapshot content: %+v", rec)
			}
		}
		f.release(release)
		for _, job := range []string{a, b} {
			if result, _ := f.waitDone(job); result.Outcome != "succeeded" {
				t.Fatalf("snapshot failed in pool: %+v", result)
			}
		}
		if readFile(t, version) != "later edit\n" {
			t.Fatal("pool changed the submitting worktree")
		}
	})

	t.Run("pool promotion with a snapshot queued", func(t *testing.T) {
		f := newFixture(t)
		f.initQueue(f.repo)
		f.ok(f.task, "pause")
		writeFile(t, filepath.Join(f.task, "app", "VERSION"), "queued snapshot\n")
		record := f.path("queued-snapshot.json")
		job, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("read=app/VERSION", "record="+record))
		f.waitWorkerExit()
		f.initPool()
		assertStateVersion(t, f, 3)
		if snap := f.poolStatus(); !snap.Paused || len(snap.Jobs) != 1 || snap.Jobs[0].ID != job {
			t.Fatalf("pool promotion lost the snapshot or pause: %+v", snap)
		}
		f.ok(f.task, "resume")
		if result, _ := f.waitDone(job); result.Outcome != "succeeded" {
			t.Fatalf("promoted snapshot failed: %+v", result)
		}
		if got := f.record(record).Reads["app/VERSION"]; got != "queued snapshot\n" {
			t.Fatalf("promoted snapshot read %q", got)
		}
	})
}
