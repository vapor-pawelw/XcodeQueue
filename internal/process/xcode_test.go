//go:build darwin

package process

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

// TestXcodebuildCancellation runs a real xcodebuild of a generated Swift
// package and cancels it mid-build. It is opt-in because it needs Xcode:
//
//	XQ_TEST_XCODE=1 DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer \
//	  go test ./internal/process -run Xcodebuild -v
func TestXcodebuildCancellation(t *testing.T) {
	if os.Getenv("XQ_TEST_XCODE") != "1" {
		t.Skip("set XQ_TEST_XCODE=1 to run against the installed Xcode")
	}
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
