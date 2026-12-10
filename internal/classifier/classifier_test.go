package classifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestHookVerdictFixtures(t *testing.T) {
	file, err := os.ReadFile("testdata/verdicts.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name    string          `json:"name"`
		Request json.RawMessage `json:"request"`
		Verdict json.RawMessage `json:"verdict"`
	}
	if err := json.Unmarshal(file, &cases); err != nil {
		t.Fatal(err)
	}
	resolve := func(_ context.Context, cwd string) (*Rules, error) {
		const worktree = "/repo/task"
		if cwd != worktree && !strings.HasPrefix(cwd, worktree+"/") {
			return nil, nil
		}
		return &Rules{
			Worktree: worktree,
			Scripts: map[string]Action{
				"scripts/generate-project": Generate,
				"scripts/launch-app":       Launch,
			},
		}, nil
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			var output bytes.Buffer
			if err := RunHook(t.Context(), bytes.NewReader(tc.Request), &output, resolve); err != nil {
				t.Fatal(err)
			}
			var want, got map[string]any
			if err := json.Unmarshal(tc.Verdict, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %s; want %s", output.String(), tc.Verdict)
			}
		})
	}
}

func TestHookErrors(t *testing.T) {
	resolveError := errors.New("registration read failed")
	resolve := func(context.Context, string) (*Rules, error) { return nil, resolveError }
	for _, input := range []string{
		"",
		"null",
		`{"schema_version":1,"command":"xcodebuild","cwd":"/repo"} {}`,
		`{"schema_version":1,"command":"xcodebuild","cwd":"relative"}`,
		`{"schema_version":2,"command":"xcodebuild","cwd":"/repo"}`,
		`{"schema_version":1,"command":"xcodebuild","cwd":"/repo","extra":true}`,
		`{"schema_version":1,"command":42,"cwd":"/repo"}`,
		`{"schema_version":1,"command":"xcodebuild","cwd":"/repo"}`,
	} {
		var output bytes.Buffer
		if err := RunHook(t.Context(), strings.NewReader(input), &output, resolve); err == nil {
			t.Errorf("expected hook error for %q", input)
		}
		if output.Len() != 0 {
			t.Errorf("unexpected stdout for %q: %s", input, output.String())
		}
	}
	_, err := Classify(t.Context(), Request{SchemaVersion: 1, Command: "xcodebuild", Cwd: "/repo"}, resolve)
	if !errors.Is(err, resolveError) {
		t.Fatalf("got %v, want wrapped resolver error", err)
	}
}

type repositoryStub struct {
	ports.Repository
	location        model.Location
	discoverErr     error
	registrationErr error
}

func (r repositoryStub) Discover(context.Context, string) (model.Location, error) {
	return r.location, r.discoverErr
}

func (r repositoryStub) Registration(_ context.Context, repo model.Repository) (model.Registration, error) {
	if repo != r.location.Repository {
		return model.Registration{}, errors.New("registration queried with a different repository identity")
	}
	return model.Registration{}, r.registrationErr
}

func TestRepositoryResolver(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "linked")
	ruleFile := filepath.Join(worktree, RuleFile)
	if err := os.MkdirAll(filepath.Dir(ruleFile), 0o755); err != nil {
		t.Fatal(err)
	}
	repo := repositoryStub{location: model.Location{
		Repository: model.Repository{GitCommonDir: filepath.Join(root, "main", ".git")},
		Worktree:   worktree,
		WorkingDir: "App",
	}}
	resolve := RepositoryResolver(repo)
	input := Request{SchemaVersion: 1, Command: "../scripts/build", Cwd: filepath.Join(root, "alias", "App")}

	verdict, err := Classify(t.Context(), input, resolve)
	if err != nil || verdict.Decision != Pass {
		t.Fatalf("absent rules: got %+v, %v", verdict, err)
	}
	if err := os.WriteFile(ruleFile, []byte(`{"schema_version":1,"scripts":{"scripts/build":"build"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	verdict, err = Classify(t.Context(), input, resolve)
	want := Match{Tool: "scripts/build", Action: Build, Cwd: input.Cwd}
	if err != nil || verdict.Decision != Block || verdict.Match == nil || *verdict.Match != want {
		t.Fatalf("linked worktree: got %+v, %v; want block with %+v", verdict, err, want)
	}

	for _, stub := range []repositoryStub{
		{discoverErr: ports.ErrNotRepository},
		{location: repo.location, registrationErr: ports.ErrUnregistered},
	} {
		verdict, err := Classify(t.Context(), input, RepositoryResolver(stub))
		if err != nil || verdict.Decision != Pass {
			t.Fatalf("outside registered repository: got %+v, %v", verdict, err)
		}
	}

	for _, invalid := range []string{
		`{"schema_version":2}`,
		`{"schema_version":1,"scripts":{"../build":"build"}}`,
		`{"schema_version":1,"scripts":{"scripts/build":"unknown"}}`,
		`{"schema_version":1} {"schema_version":1}`,
	} {
		if err := os.WriteFile(ruleFile, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Classify(t.Context(), input, resolve); err == nil {
			t.Errorf("expected config error for %s", invalid)
		}
	}
}
