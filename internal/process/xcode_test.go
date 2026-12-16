//go:build darwin

package process

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

// The Xcode tests are opt-in because they need Xcode:
//
//	XQ_TEST_XCODE=1 DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer \
//	  go test ./internal/process -run Xcodebuild -v

// TestXcodebuildCancellation runs a real xcodebuild of a generated Swift
// package and cancels it mid-build.
func TestXcodebuildCancellation(t *testing.T) {
	skipWithoutXcode(t)
	dir := t.TempDir()
	writeSwiftPackage(t, dir, 400)
	opts := Options{GracePeriod: 15 * time.Second, PollPeriod: 50 * time.Millisecond}
	s := New(opts)
	spec := newSpec(t, []string{
		"xcodebuild", "-scheme", "Heavy", "-destination", "platform=macOS",
		"-derivedDataPath", filepath.Join(dir, "DerivedData"), "build",
	})
	spec.Directory = dir
	h := start(t, s, spec)
	waitForLogWithin(t, s, spec, `(?m)^(SwiftCompile|SwiftDriver|CompileSwift|Compiling)`, 1, 2*time.Minute)
	time.Sleep(500 * time.Millisecond)

	identity := h.Identity()
	members, err := liveMembers(&identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("group members before cancel: %s", describe(members))
	services := buildServices(t)
	t.Logf("build service processes before cancel: %s", describe(services))
	for _, p := range services {
		// Other Xcode sessions can have their own service. Only a child
		// of this client indicates a separate build service for our job.
		if p.PPID == identity.PID && (p.Comm == "SWBBuildService" || p.Comm == "XCBBuildService") {
			t.Errorf("xcodebuild launched a separate %s during compilation", p.Comm)
		}
		if !containsPID(members, p.PID) {
			t.Logf("build service %d is outside the job session (ppid %d, pgid %d)", p.PID, p.PPID, p.PGID)
		}
	}

	begin := time.Now()
	h.RequestStop()
	res := wait(t, h)
	t.Logf("stopped in %v: exit=%v activity=%s diag=%+v", time.Since(begin), deref(res.ExitCode), res.Activity, res.Diagnostic)
	if res.StopReason != model.StopRequested || res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	for _, p := range members {
		assertGone(t, p.PID)
	}
	if activity, err := s.Inspect(context.Background(), &identity, spec); err != nil || activity != model.ActivityStopped {
		t.Fatalf("inspect after cancel: %v %v", activity, err)
	}
	t.Logf("build service processes after cancel: %s", describe(buildServices(t)))
	tail, _ := s.Tail(context.Background(), spec.Log, 2)
	t.Logf("log tail:\n%s", tail)
}

func skipWithoutXcode(t *testing.T) {
	t.Helper()
	if os.Getenv("XQ_TEST_XCODE") != "1" {
		t.Skip("set XQ_TEST_XCODE=1 to run against the installed Xcode")
	}
}

func xcodebuildArgv(dir string) []string {
	return []string{
		"xcodebuild", "-scheme", "Heavy", "-destination", "platform=macOS",
		"-derivedDataPath", filepath.Join(dir, "DerivedData"), "build",
	}
}

// TestXcodebuildCleanBuild checks that a successful real build, with the
// platform helpers xcodebuild starts and whose environments are redacted,
// verifies as stopped instead of blocking the next job.
func TestXcodebuildCleanBuild(t *testing.T) {
	skipWithoutXcode(t)
	s := New(Options{})
	spec := newSpec(t, nil)
	writeSwiftPackage(t, spec.Directory, 3)
	spec.Argv = xcodebuildArgv(spec.Directory)
	h := start(t, s, spec)
	res := wait(t, h)
	tail, _ := s.Tail(context.Background(), spec.Log, 5)
	t.Logf("result: exit=%v activity=%s diag=%+v\n%s", deref(res.ExitCode), res.Activity, res.Diagnostic, tail)
	if res.ExitCode == nil || *res.ExitCode != 0 || res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	identity := h.Identity()
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityStopped {
			t.Fatalf("inspect after build (identity %v): %v %v", id, activity, err)
		}
	}
}

// TestXcodebuildWorkerKilledBeforeIdentityRecord is the recurrence test with
// a real xcodebuild: the worker is SIGKILLed after launching the build and
// before recording its identity. Output goes to a file because the log pipe
// closes with the worker.
func TestXcodebuildWorkerKilledBeforeIdentityRecord(t *testing.T) {
	skipWithoutXcode(t)
	for _, tc := range []struct {
		name  string
		setup string
	}{
		// The launch lock proves the build live.
		{"lock_held", ""},
		// Without the lock the scan must find the build: toolchain tools
		// carry the marker, and platform binaries are tied by OS evidence.
		{"lock_closed", "exec 3<&- && "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := newSpec(t, nil)
			writeSwiftPackage(t, spec.Directory, 400)
			out := filepath.Join(spec.Directory, "build.log")
			spec.Argv = []string{"/bin/sh", "-c", tc.setup + `exec "$@" >build.log 2>&1`, "sh"}
			spec.Argv = append(spec.Argv, xcodebuildArgv(spec.Directory)...)
			pid := crashStart(t, spec)
			waitOrphaned(t, pid)
			for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
				data, _ := os.ReadFile(out)
				if regexp.MustCompile(`(?m)^(SwiftCompile|SwiftDriver|CompileSwift|Compiling)`).Match(data) {
					break
				}
				if time.Now().After(deadline) || !alive(pid) {
					t.Fatalf("build did not start compiling:\n%s", data)
				}
			}
			s := New(Options{})
			activity, err := s.Inspect(context.Background(), nil, spec)
			t.Logf("inspect during build: %v %v", activity, err)
			if scan, err := scanJob(spec, startTimeOf(time.Now().Add(-10*time.Minute)), nil); err == nil {
				t.Logf("scan: marked %s; opaque tied by OS evidence: %s", describe(scan.marked), scan.describeUnknown())
			}
			if activity == model.ActivityStopped {
				t.Fatal("inspect reported a running build as stopped")
			}
			t.Logf("build service processes: %s", describe(buildServices(t)))
			syscall.Kill(-pid, syscall.SIGKILL)
			assertGone(t, pid)
			begin := time.Now()
			inspectUntilStopped(t, s, spec, nil)
			t.Logf("verified stopped %v after killing the build", time.Since(begin))
		})
	}
}

func buildServices(t *testing.T) []procInfo {
	procs, err := listUser(os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(procs, func(p procInfo) bool {
		return p.Zombie || !strings.Contains(p.Comm, "BuildService")
	})
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func writeSwiftPackage(t *testing.T, dir string, files int) {
	t.Helper()
	write := func(name, content string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Package.swift", `// swift-tools-version:5.9
import PackageDescription
let package = Package(name: "Heavy", platforms: [.macOS(.v13)],
  products: [.library(name: "Heavy", targets: ["Heavy"])], targets: [.target(name: "Heavy")])
`)
	for i := range files {
		var b strings.Builder
		fmt.Fprintf(&b, "public struct Item%d {\n", i)
		// Type-checker heavy expressions keep the compiler busy.
		for j := range 40 {
			fmt.Fprintf(&b, "  public static func f%d(_ x: Double) -> Double { return x * 1.5 + x / 2.0 - x * 3.0 + x + 1.0 - 2.0 * x + 0.5 * x - x / 4.0 + Double(%d) }\n", j, j)
		}
		b.WriteString("}\n")
		write(fmt.Sprintf("Sources/Heavy/Item%d.swift", i), b.String())
	}
}
