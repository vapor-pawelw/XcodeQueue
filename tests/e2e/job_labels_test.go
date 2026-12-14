package e2e

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

func TestJobLabelsThroughQueueAndHistory(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	branch := f.git(f.task, "branch", "--show-current")
	labels := model.JobLabels{
		Title: "Ponów zakup po awarii", BranchLabel: "Powrót do koszyka",
		Description: "Czy po odzyskaniu sieci koszyk zawiera ten sam produkt?",
	}
	argv := []string{"/bin/echo", "--title", "program flag"}
	args := []string{"--request-id", "same", "--title", labels.Title, "--branch-label", labels.BranchLabel, "--description", labels.Description}
	ref, _ := f.submit(f.task, args, argv)
	again, _ := f.submit(f.task, []string{"--request-id", "same", "--title", "A different title"}, argv)
	if again != ref {
		t.Fatal("different title scheduled a second job")
	}
	check := func(j model.JobStatus) {
		t.Helper()
		if j.ID != ref || j.JobLabels != labels || j.Branch != branch || !slices.Equal(j.Argv, argv) {
			t.Fatalf("changed job details: %+v", j)
		}
	}
	var q model.QueueStatus
	raw := f.ok(f.repo, "status", "--history-limit", "0", "--json")
	if err := json.Unmarshal([]byte(raw.stdout), &q); err != nil || len(q.Jobs) != 1 {
		t.Fatal(raw)
	}
	check(q.Jobs[0])
	if strings.Contains(readFile(t, filepath.Join(f.stateDir, "state.json")), labels.Title) {
		t.Fatal("worker schema changed")
	}
	f.ok(f.task, "resume")
	done, waited := f.waitDone(ref)
	if done.Outcome != "succeeded" || strings.TrimSpace(f.ok(f.repo, "logs", ref).stdout) != "--title program flag" {
		t.Fatal(done)
	}
	for _, text := range []string{waited.stdout, f.ok(f.repo, "status", ref).stdout, f.ok(f.task, "status").stdout} {
		for _, want := range []string{labels.Title, labels.BranchLabel, labels.Description, branch} {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q in %s", want, text)
			}
		}
	}
	var single model.SingleJobStatus
	raw = f.ok(f.task, "status", ref, "--json")
	if err := json.Unmarshal([]byte(raw.stdout), &single); err != nil {
		t.Fatal(err)
	}
	check(single.Job)
	plain, _ := f.submit(f.task, nil, []string{"/usr/bin/true"})
	f.waitDone(plain)
	raw = f.ok(f.repo, "status", plain, "--json")
	for _, name := range []string{"title", "branch_label", "description"} {
		if strings.Contains(raw.stdout, "\""+name+"\"") {
			t.Fatal("extra label in an unlabeled job", raw)
		}
	}
	raw = f.ok(f.repo, "status", "--json")
	if err := json.Unmarshal([]byte(raw.stdout), &q); err != nil || len(q.Jobs) != 2 {
		t.Fatal(raw)
	}
	check(q.Jobs[0])
	f.waitRefReleased(ref)
}
