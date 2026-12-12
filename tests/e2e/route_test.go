package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A tool's working directory can differ from both the session directory
// and the directory in which the user registered the repository.
func TestRouteBuildDirectory(t *testing.T) {
	f := newFixture(t)
	app := filepath.Join(f.task, "app")
	alias := filepath.Join(f.other, "Task App")
	if err := os.Symlink(app, alias); err != nil {
		t.Fatal(err)
	}
	type route struct {
		Version      int    `json:"schema_version"`
		Decision     string `json:"decision"`
		Cwd          string `json:"cwd"`
		Worktree     string `json:"worktree"`
		WorkingDir   string `json:"working_dir"`
		RepositoryID string `json:"repository_id"`
	}
	check := func(target, decision, cwd string) route {
		t.Helper()
		got := f.ok(f.other, "-C", target, "route", "--json")
		var result route
		if err := json.Unmarshal([]byte(got.stdout), &result); err != nil || result.Version != 1 || result.Decision != decision || result.Cwd != cwd {
			t.Fatalf("route for %s: %v\n%s", target, err, got)
		}
		return result
	}
	check(f.root, "direct", f.root)
	unregistered := check(alias, "direct", app)
	if exists(filepath.Join(f.home, ".local", "state")) {
		t.Fatal("routing created queue state")
	}
	f.initQueue(f.repo)
	main := check(f.repo, "queue", f.repo)
	task := check("../task/app", "queue", app)
	viaLink := check("Task App/..", "queue", f.task)
	check(alias, "queue", app)
	if task.WorkingDir != "app" || task.Worktree != f.task || main.Worktree != f.repo || viaLink.WorkingDir != "." ||
		main.RepositoryID != filepath.Base(f.stateDir) || task.RepositoryID != main.RepositoryID ||
		task.RepositoryID != unregistered.RepositoryID || viaLink.RepositoryID != task.RepositoryID {
		t.Fatalf("unexpected mapping from task to queue: %+v %+v %+v", main, task, viaLink)
	}
	clone := filepath.Join(f.root, "separate clone")
	f.git(f.root, "clone", "-q", f.repo, clone)
	if check(clone, "direct", clone).RepositoryID == main.RepositoryID {
		t.Fatal("independent clone inherited registration")
	}
	if got := f.ok(f.repo, "-C", f.other, "route"); got.stdout != "direct\n" {
		t.Fatal(got)
	}
	// Explicit xq run is never a fallback execution API.
	sentinel := f.path("unmanaged")
	f.refuse(f.repo, "-C", f.other, "run", "--", "/usr/bin/touch", sentinel)
	if exists(sentinel) {
		t.Fatal("an explicit submission to an unmanaged project executed locally")
	}
	f.ok(f.other, "-C", alias, "pause")
	if got := f.ok(f.task, "route"); got.stdout != "queue\n" {
		t.Fatal(got)
	}
	writeFile(t, filepath.Join(app, "VERSION"), "edit in linked worktree\n")
	evidence := f.path("agent.json")
	args := append([]string{"-C", "Task App", "run", "--snapshot", "--"}, fixtureArgv("read=VERSION", "record="+evidence)...)
	id := strings.TrimSpace(f.ok(f.other, args...).stdout)
	f.ok(f.other, "-C", f.repo, "resume")
	f.ok(f.other, "-C", app, "wait", id)
	got := f.record(evidence)
	if got.Cwd != filepath.Join(f.builder, "app") || got.Reads["VERSION"] != "edit in linked worktree\n" || f.job(id).SourcePath != f.task {
		t.Fatalf("lost source or directory: %+v", got)
	}
	// Registering a second clone does not change the first queue, or
	// cause a third repository to inherit either registration.
	f.ok(f.task, "-C", clone, "init")
	second := check(clone, "queue", clone)
	if second.RepositoryID == main.RepositoryID || check(app, "queue", app).RepositoryID != main.RepositoryID {
		t.Fatal("routing confused separate registrations")
	}
	check(f.other, "direct", f.other)
}

func TestRouteDoesNotReleaseABrokenLinkedWorktree(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	marker := filepath.Join(f.task, ".git")
	original := readFile(t, marker)
	defer writeFile(t, marker, original)
	writeFile(t, marker, "gitdir: "+filepath.Join(f.root, "moved-admin-directory")+"\n")
	if got := f.run(f.other, "-C", f.task, "route", "--json"); got.code == 0 || got.stdout != "" || got.stderr == "" {
		t.Fatalf("damaged checkout should fail routing: %s", got)
	}
	writeFile(t, marker, original)
	if got := f.ok(f.other, "-C", f.task, "route"); got.stdout != "queue\n" {
		t.Fatal(got)
	}
}

func TestRouteRefusesAmbiguousResults(t *testing.T) {
	f := newFixture(t)
	for _, args := range [][]string{
		{"-C"}, {"-C", "", "route"}, {"-C", f.task}, {"-C", "not-here", "route"},
		{"-C", "README.md", "route", "--json"}, {"route", "--json", "--json"}, {"route", "run"},
	} {
		if got := f.run(f.task, args...); got.code == 0 || got.stdout != "" {
			t.Errorf("expected argument or path error, got %s", got)
		}
	}
	f.initQueue(f.repo)
	name := filepath.Join(f.stateDir, "registration.json")
	prev := readFile(t, name)
	defer writeFile(t, name, prev)
	writeFile(t, name, "{")
	for _, problem := range []string{"corrupt", "missing"} {
		if problem == "missing" {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
		if got := f.run(f.task, "route", "--json"); got.code == 0 || got.stdout != "" || got.stderr == "" {
			t.Errorf("%s registration must never be treated as direct: %s", problem, got)
		}
	}
}
