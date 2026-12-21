//go:build darwin

package process

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/ports"
)

func TestDiscoverNestedXcodeBases(t *testing.T) {
	for _, name := range []string{"rules_xcodeproj.noindex/build_output_base", "rules_xcodeproj.noindex/indexbuild_output_base", "execroot/_rules_xcodeproj/build_output_base", "wrapper/opaque"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			cache := bazelDefaultRoots()[1]
			outer := filepath.Join(cache, "project-key")
			c, base, since := retiredFixtureAt(t, filepath.Join(outer, name))
			c.spec.BazelOutputBase = ""
			c.spec.Argv = []string{"xcodebuild", "test"}
			c.spec.ClientExit.Code = 65
			if !strings.HasPrefix(name, "wrapper/") {
				// The generator has its own output base. Its older client
				// must not obscure the nested build's lock and workspace.
				markBazelCandidate(t, outer, c.spec.BuilderRoot, time.Now().Add(-time.Hour))
			}
			for _, opt := range []ports.BazelLocation{{}, {SearchRoot: cache}, {OutputBase: base}} {
				if got := observeBazelBase(t.Context(), c.spec, since, opt, &ports.BazelReport{}); got != "retired_records_match" {
					t.Fatalf("%+v: %s", opt, got)
				}
			}
			if err := checkRetiredBazel(t.Context(), c, since, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if err := c.spec.ClientExit.Recheck.StartupLock.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func markBazelCandidate(t *testing.T, path, ws string, when time.Time) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"DO_NOT_BUILD_HERE": ws, "lock": "fixture"} {
		file := filepath.Join(path, name)
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, when, when); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBazelSearchScope(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cache := bazelDefaultRoots()[1]
	c, base, since := retiredFixtureAt(t, filepath.Join(cache, "nonstandard", "project"))
	c.spec.BazelOutputBase = ""
	assert := func(want string, opts ports.BazelLocation) {
		t.Helper()
		if got := observeBazelBase(t.Context(), c.spec, since, opts, &ports.BazelReport{}); got != want {
			t.Fatalf("expected %s, got %s", want, got)
		}
	}
	automatic := ports.BazelLocation{}
	wrong := t.TempDir()
	assert("output_base_not_found", ports.BazelLocation{SearchRoot: wrong})
	assert("hint_unavailable", ports.BazelLocation{OutputBase: filepath.Join(cache, "missing")})
	assert("search_root_unavailable", ports.BazelLocation{SearchRoot: filepath.Join(cache, "missing")})
	assert("search_root_unavailable", ports.BazelLocation{SearchRoot: "/"})
	if err := os.Symlink("/", filepath.Join(wrong, "root")); err != nil {
		t.Fatal(err)
	}
	assert("search_root_unavailable", ports.BazelLocation{SearchRoot: filepath.Join(wrong, "root")})
	if err := os.Symlink(base, filepath.Join(wrong, "outside")); err != nil {
		t.Fatal(err)
	}
	assert("output_base_not_found", ports.BazelLocation{SearchRoot: wrong})

	when := c.spec.ClientExit.At.Add(-time.Second)
	for name, ws := range map[string]string{
		"other":              c.spec.BuilderRoot + "-other",
		"sibling":            filepath.Join(c.spec.BuilderRoot, "other"),
		"prefix":             c.spec.Directory + "-other",
		"dotdot":             c.spec.Directory + "/../app",
		"child-with-newline": c.spec.Directory + "\n",
	} {
		markBazelCandidate(t, filepath.Join(cache, name), ws, when)
	}
	assert("retired_records_match", automatic)
	c.spec.Argv = append(c.spec.Argv, "--output_base="+wrong)
	assert("output_base_not_found", automatic)
	assert("hint_mismatch", ports.BazelLocation{SearchRoot: cache})
	c.spec.Argv = c.spec.Argv[:len(c.spec.Argv)-1]
	// Never choose the newest record when there could be two clients.
	markBazelCandidate(t, filepath.Join(cache, "also-matches"), c.spec.Directory, when)
	assert("multiple_output_bases", automatic)
	assert("multiple_output_bases", ports.BazelLocation{SearchRoot: cache})
	if err := checkRetiredBazel(t.Context(), c, since, func() error { return nil }); err == nil || c.spec.ClientExit.Recheck.StartupLock != nil {
		t.Fatal("ambiguous discovery transferred the lock")
	}
}

func TestBazelSearchRefusesAmbiguousDirectBase(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cache := bazelDefaultRoots()[1]
	c, _, since := retiredFixture(t)
	markBazelCandidate(t, filepath.Join(cache, "outer", "rules_xcodeproj.noindex", "build_output_base"), c.spec.BuilderRoot, c.spec.ClientExit.At)
	if got := observeBazelBase(t.Context(), c.spec, since, ports.BazelLocation{}, &ports.BazelReport{}); got != "multiple_output_bases" {
		t.Fatal("direct candidate hid a second client", got)
	}
}

func TestBazelSearchDetectsSecondCandidateDuringVerification(t *testing.T) {
	cache := t.TempDir()
	c, _, since := retiredFixtureAt(t, filepath.Join(cache, "first"))
	c.spec.BazelOutputBase = ""
	c.spec.ClientExit.Recheck.SearchRoot = cache
	err := checkRetiredBazel(t.Context(), c, since, func() error {
		markBazelCandidate(t, filepath.Join(cache, "second"), c.spec.BuilderRoot, c.spec.ClientExit.At)
		return nil
	})
	if err == nil || c.spec.ClientExit.Recheck.StartupLock != nil {
		t.Fatal("cache changed but verification succeeded")
	}
}

func TestBazelSearchBounded(t *testing.T) {
	cache := t.TempDir()
	c, _, since := retiredFixtureAt(t, filepath.Join(cache, "first"))
	c.spec.BazelOutputBase = ""
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := observeBazelBase(ctx, c.spec, since, ports.BazelLocation{SearchRoot: cache}, &ports.BazelReport{}); got != "interrupted" {
		t.Fatal(got)
	}
	s := bazelSearch{builder: c.spec.BuilderRoot, dir: c.spec.Directory, dirs: 1, entries: 100, seen: map[string]bool{}}
	if err := s.walk(t.Context(), cache, 0); err != searchIncomplete {
		t.Fatal("ignored directory budget", err)
	}
	s = bazelSearch{builder: c.spec.BuilderRoot, dir: c.spec.Directory, dirs: 100, entries: 0, seen: map[string]bool{}}
	if err := s.walk(t.Context(), cache, 0); err != searchIncomplete {
		t.Fatal("ignored entry budget", err)
	}
}

func TestRememberedBazelLocation(t *testing.T) {
	for _, mode := range []string{"private", "corrupt", "different-launch", "insecure-mode", "multiple", "replaced-lock", "replaced-base", "wrong-hint", "missing-retirement", "moved-root"} {
		t.Run(mode, func(t *testing.T) {
			c, base, since := retiredFixture(t)
			c.spec.BazelOutputBase = ""
			base, err := filepath.EvalSymlinks(base)
			if err != nil {
				t.Fatal(err)
			}
			record, ok := identifyBazelBase(base, since)
			if !ok {
				t.Fatal("fixture location missing")
			}
			path, err := bazelLocationPath(c.spec.Log)
			if err != nil {
				t.Fatal(err)
			}
			want := "retired_records_match"
			switch mode {
			case "different-launch":
				record.Start = startTimeOf(time.Now()).String()
				want = "location_record_unreadable"
			case "multiple":
				record.Multiple = true
				want = "multiple_output_bases"
			case "replaced-lock", "replaced-base":
				from := base
				if mode == "replaced-lock" {
					from = filepath.Join(base, "lock")
				}
				if err := os.Rename(from, from+"-old"); err != nil {
					t.Fatal(err)
				}
				if mode == "replaced-lock" {
					data, err := os.ReadFile(from + "-old")
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(from, data, 0600); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Mkdir(base, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(from+"-old/lock", filepath.Join(base, "lock")); err != nil {
						t.Fatal(err)
					}
				}
				want = "recorded_base_changed"
			case "wrong-hint":
				c.spec.ClientExit.Recheck.OutputBase = t.TempDir()
				want = "hint_mismatch"
			case "missing-retirement":
				if err := os.WriteFile(filepath.Join(base, "server", "server.pid.txt"), []byte("123"), 0600); err != nil {
					t.Fatal(err)
				}
				want = "server_files_present"
			case "moved-root":
				if err := os.Rename(base, base+"-old"); err != nil {
					t.Fatal(err)
				}
				c.spec.ClientExit.Recheck.OutputBase = base + "-old"
				want = "recorded_base_changed"
			}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "corrupt" {
				data = []byte("{")
				want = "location_record_unreadable"
			}
			if err := writeJobEvidence(path, data); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("location record is not private", err)
			}
			if mode == "insecure-mode" {
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
				want = "location_record_unreadable"
			}
			// A recorded location cannot be replaced by an otherwise valid
			// default path or an explicit hint.
			if got := observeBazelBase(t.Context(), c.spec, since, c.spec.ClientExit.Recheck.BazelLocation, &ports.BazelReport{}); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			err = checkRetiredBazel(t.Context(), c, since, func() error { return nil })
			guard := c.spec.ClientExit.Recheck.StartupLock
			if guard != nil {
				defer guard.Close()
			}
			if (err == nil) != (mode == "private") || (guard != nil) != (mode == "private") {
				t.Fatalf("incorrect lock handoff: %v", err)
			}
		})
	}
}
