package classifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"xcodequeue/internal/ports"
)

// Rules apply to one registered worktree. Script keys are paths relative to its
// root. Resolve returns nil rules for an unrelated directory.
type Rules struct {
	Worktree string
	Cwd      string // Canonical cwd if available, for resolving relative scripts.
	Scripts  map[string]Action
}

type Resolver func(context.Context, string) (*Rules, error)

const RuleFile = ".xcodequeue/classifier.json"

type RouteDecision string

const (
	Queue  RouteDecision = "queue"
	Direct RouteDecision = "direct"
)

// Route describes where a build originating in Cwd belongs. Linked checkouts
// share the repository ID, but each supplies its own worktree and subdirectory.
type Route struct {
	SchemaVersion int           `json:"schema_version"`
	Decision      RouteDecision `json:"decision"`
	Cwd           string        `json:"cwd"`
	RepositoryID  string        `json:"repository_id,omitempty"`
	Worktree      string        `json:"worktree,omitempty"`
	WorkingDir    string        `json:"working_dir,omitempty"`
}

// ResolveRoute is the read-only policy shared by xq route and all adapters.
// Registration, not worker availability, determines whether to use the queue.
func ResolveRoute(ctx context.Context, repo ports.Repository, cwd string) (Route, error) {
	route := Route{SchemaVersion: SchemaVersion, Decision: Direct, Cwd: cwd}
	loc, err := repo.Discover(ctx, cwd)
	if errors.Is(err, ports.ErrNotRepository) {
		return route, nil
	}
	if err != nil {
		return Route{}, err
	}
	route.Worktree, route.WorkingDir = loc.Worktree, loc.WorkingDir
	route.Cwd = filepath.Join(loc.Worktree, filepath.FromSlash(loc.WorkingDir))
	route.RepositoryID = loc.Repository.ID
	read := repo.Registration
	if registered, ok := repo.(ports.PoolRepository); ok {
		read = registered.ReadRegistration
	}
	_, err = read(ctx, loc.Repository)
	if errors.Is(err, ports.ErrUnregistered) {
		return route, nil
	}
	if err != nil {
		return Route{}, err
	}
	route.Decision = Queue
	return route, nil
}

// Script rules are read only from the actual registered source checkout.
func RepositoryResolver(repo ports.Repository) Resolver {
	return func(ctx context.Context, cwd string) (*Rules, error) {
		route, err := ResolveRoute(ctx, repo, cwd)
		// A shell command can first create a directory that doesn't exist yet.
		if errors.Is(err, fs.ErrNotExist) {
			if _, statErr := os.Stat(cwd); errors.Is(statErr, fs.ErrNotExist) {
				return nil, nil
			}
		}
		if err != nil || route.Decision != Queue {
			return nil, err
		}
		scripts, err := loadScripts(filepath.Join(route.Worktree, RuleFile))
		if err != nil {
			return nil, err
		}
		return &Rules{
			Worktree: route.Worktree,
			Cwd:      route.Cwd,
			Scripts:  scripts,
		}, nil
	}
}

func loadScripts(path string) (map[string]Action, error) {
	// The config supplies data only. Require a regular file before reading.
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64*1024 {
		return nil, fmt.Errorf("%s must be a regular file no larger than 64 KiB", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var config struct {
		SchemaVersion int               `json:"schema_version"`
		Scripts       map[string]Action `json:"scripts"`
	}
	decoder := json.NewDecoder(io.LimitReader(file, 64*1024+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s must contain one JSON object", path)
	}
	if config.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported %s schema_version %d", path, config.SchemaVersion)
	}
	for script, action := range config.Scripts {
		if script == "." || !fs.ValidPath(script) {
			return nil, fmt.Errorf("%s has an invalid repository-relative script path", path)
		}
		switch action {
		case Build, Test, Generate, Launch:
		default:
			return nil, fmt.Errorf("%s has an invalid script action", path)
		}
	}
	return config.Scripts, nil
}
