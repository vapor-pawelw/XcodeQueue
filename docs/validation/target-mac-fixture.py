#!/usr/bin/env python3
"""Run the XQ-19 surrogate in a fresh private directory and print job evidence."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shlex
import subprocess
import tempfile
import time

# Two dependency-free iOS targets and one shared scheme.
PROJECT = r'''// !$*UTF8*$!
{
 archiveVersion = 1;
 objectVersion = 56;
 objects = {
  A00000000000000000000001 = {isa = PBXProject; mainGroup = A00000000000000000000002; buildConfigurationList = A00000000000000000000003; targets = (A00000000000000000000004, A00000000000000000000005); };
  A00000000000000000000002 = {isa = PBXGroup; children = (A00000000000000000000006, A00000000000000000000007, A00000000000000000000008, A00000000000000000000009); sourceTree = "<group>"; };
  A00000000000000000000003 = {isa = XCConfigurationList; buildConfigurations = (A0000000000000000000000A); defaultConfigurationName = Debug; };
  A00000000000000000000004 = {isa = PBXNativeTarget; name = Probe; productName = Probe; productType = "com.apple.product-type.application"; productReference = A00000000000000000000008; buildConfigurationList = A0000000000000000000000B; buildPhases = (A0000000000000000000000C, A0000000000000000000000D); };
  A00000000000000000000005 = {isa = PBXNativeTarget; name = ProbeTests; productName = ProbeTests; productType = "com.apple.product-type.bundle.unit-test"; productReference = A00000000000000000000009; buildConfigurationList = A0000000000000000000000E; buildPhases = (A0000000000000000000000F); };
  A00000000000000000000006 = {isa = PBXFileReference; lastKnownFileType = sourcecode.c.objc; path = App.m; sourceTree = "<group>"; };
  A00000000000000000000007 = {isa = PBXFileReference; lastKnownFileType = sourcecode.c.objc; path = Tests.m; sourceTree = "<group>"; };
  A00000000000000000000008 = {isa = PBXFileReference; explicitFileType = wrapper.application; path = Probe.app; sourceTree = BUILT_PRODUCTS_DIR; };
  A00000000000000000000009 = {isa = PBXFileReference; explicitFileType = wrapper.cfbundle; path = ProbeTests.xctest; sourceTree = BUILT_PRODUCTS_DIR; };
  A0000000000000000000000A = {isa = XCBuildConfiguration; name = Debug; buildSettings = {SDKROOT = iphoneos; IPHONEOS_DEPLOYMENT_TARGET = 17.0; CODE_SIGNING_ALLOWED = NO; GENERATE_INFOPLIST_FILE = YES; ENABLE_USER_SCRIPT_SANDBOXING = NO; }; };
  A0000000000000000000000B = {isa = XCConfigurationList; buildConfigurations = (A00000000000000000000010); defaultConfigurationName = Debug; };
  A0000000000000000000000C = {isa = PBXSourcesBuildPhase; buildActionMask = 2147483647; files = (A00000000000000000000011); runOnlyForDeploymentPostprocessing = 0; };
  A0000000000000000000000D = {isa = PBXShellScriptBuildPhase; name = "Cancellation probe"; buildActionMask = 2147483647; files = (); alwaysOutOfDate = 1; runOnlyForDeploymentPostprocessing = 0; showEnvVarsInLog = 0; shellPath = /bin/sh; shellScript = "if [ -n \"$XQ19_TICKS\" ]; then exec /bin/sh \"$SRCROOT/Tick.sh\" \"$XQ19_TICKS\"; fi"; };
  A0000000000000000000000E = {isa = XCConfigurationList; buildConfigurations = (A00000000000000000000012); defaultConfigurationName = Debug; };
  A0000000000000000000000F = {isa = PBXSourcesBuildPhase; buildActionMask = 2147483647; files = (A00000000000000000000013); runOnlyForDeploymentPostprocessing = 0; };
  A00000000000000000000010 = {isa = XCBuildConfiguration; name = Debug; buildSettings = {PRODUCT_NAME = Probe; PRODUCT_BUNDLE_IDENTIFIER = org.xq19.Probe; }; };
  A00000000000000000000011 = {isa = PBXBuildFile; fileRef = A00000000000000000000006; };
  A00000000000000000000012 = {isa = XCBuildConfiguration; name = Debug; buildSettings = {PRODUCT_NAME = ProbeTests; PRODUCT_BUNDLE_IDENTIFIER = org.xq19.ProbeTests; }; };
  A00000000000000000000013 = {isa = PBXBuildFile; fileRef = A00000000000000000000007; };
 };
 rootObject = A00000000000000000000001;
}
'''

SCHEME = '''<Scheme version="1.7">
 <BuildAction><BuildActionEntries>
  <BuildActionEntry buildForTesting="YES" buildForRunning="YES" buildForProfiling="NO" buildForArchiving="NO" buildForAnalyzing="NO">
   <BuildableReference BuildableIdentifier="primary" BlueprintIdentifier="A00000000000000000000004" BuildableName="Probe.app" BlueprintName="Probe" ReferencedContainer="container:Probe.xcodeproj"/>
  </BuildActionEntry>
 </BuildActionEntries></BuildAction>
 <TestAction buildConfiguration="Debug"><Testables>
  <TestableReference skipped="NO" parallelizable="NO">
   <BuildableReference BuildableIdentifier="primary" BlueprintIdentifier="A00000000000000000000005" BuildableName="ProbeTests.xctest" BlueprintName="ProbeTests" ReferencedContainer="container:Probe.xcodeproj"/>
  </TestableReference>
 </Testables></TestAction>
</Scheme>
'''

TICK = '''set -eu
printf '%s\n' "$$" > "$1.pid"
i=0
while [ "$i" -lt 120 ]; do
  printf '%s\n' "$i" >> "$1"
  /bin/sleep 1
  i=$((i + 1))
done
'''

STEVE = '''#!/bin/sh
set -eu
printf 'cwd=%s\n' "$(pwd -P)"
printf 'argv=<%s>\n' "$@"
if [ "$1" = build ]; then exec /bin/sh ./Tick.sh "$2"; fi
'''

PAYLOAD = b"XQ-19 synthetic Vendor payload\x00\x01\xff\n"
OID = hashlib.sha256(PAYLOAD).hexdigest()


def write(path, content):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)


def wait_until(check, seconds=40):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if result := check():
            return result
        time.sleep(0.2)
    raise RuntimeError(f"condition did not hold within {seconds}s")


class Fixture:
    def __init__(self, path, mode, cached, env):
        self.path = path
        self.mode = mode
        self.main = path / "repo"
        self.task = path / "task"
        self.cwd = self.task / "App"
        self.env = env
        self.main.mkdir(parents=True)
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "XQ-19")
        self.git("config", "user.email", "xq19@example.invalid")
        self.git("lfs", "install", "--local", "--skip-smudge", "--skip-repo")
        self.git("lfs", "track", "Vendor/payload.bin")
        vendor = self.main / "Vendor/payload.bin"
        vendor.parent.mkdir()
        vendor.write_bytes(PAYLOAD)
        write(self.main / ".gitignore", "/local-note\n")
        write(self.main / "App/Probe.xcodeproj/project.pbxproj", PROJECT)
        write(self.main / "App/Probe.xcodeproj/xcshareddata/xcschemes/Probe.xcscheme", SCHEME)
        write(self.main / "App/Tick.sh", TICK)
        write(self.main / "App/App.m", '''#import <Foundation/Foundation.h>
#import "Value.h"
int main(void) { return [PROBE_VALUE length] == 0; }
''')
        write(self.main / "App/Tests.m", '''#import <XCTest/XCTest.h>
#import "Value.h"
@interface ProbeTests : XCTestCase @end
@implementation ProbeTests
- (void)testUsesLocalCommit { XCTAssertEqualObjects(PROBE_VALUE, @"local-only"); }
@end
''')
        write(self.main / "App/Value.h", '#define PROBE_VALUE @"base"\n')
        write(self.main / "App/WORKSPACE", 'workspace(name = "xq19")\n')
        write(self.main / "App/BUILD", '''genrule(name = "probe", outs = ["probe.txt"], cmd = "echo xq19 > $@")
genrule(
    name = "cancel_probe",
    srcs = ["Tick.sh"],
    outs = ["cancel-probe.txt"],
    cmd = '/bin/sh $(location Tick.sh) "$(XQ19_TICKS)" && touch "$@"',
    local = True,
)
''')
        self.git("add", ".")
        self.git("commit", "-qm", "base")
        self.base = self.git("rev-parse", "HEAD")
        # Make the original checkout a clean, skip-smudge checkout with pointer bytes.
        vendor.unlink()
        self.git("checkout", "--", "Vendor/payload.bin")
        self.pointer = self.git("show", "HEAD:Vendor/payload.bin") + "\n"
        assert self.pointer == (
            f"version https://git-lfs.github.com/spec/v1\noid sha256:{OID}\nsize {len(PAYLOAD)}\n"
        )
        self.git("worktree", "add", "-qb", "task", self.task)
        write(self.cwd / "Value.h", '#define PROBE_VALUE @"local-only"\n')
        self.git("commit", "-qam", "local task commit", cwd=self.task)
        self.commit = self.git("rev-parse", "HEAD", cwd=self.task)
        write(self.cwd / "Value.h", '#define PROBE_VALUE @"uncommitted edit"\n')
        write(self.main / "local-note", "keep me\n")
        assert self.commit != self.base and not self.git("remote")
        assert self.git("status", "--porcelain") == ""
        self.object = self.main / ".git/lfs/objects" / OID[:2] / OID[2:4] / OID
        assert self.object.read_bytes() == PAYLOAD
        if not cached:
            self.object.unlink()
        flags = ["--use-main-worktree"] if mode == "main_worktree" else []
        registration = self.xq("init", *flags).stdout
        print(registration, end="")
        status = self.status()
        assert status["builder"]["mode"] == mode
        self.builder = Path(status["builder"]["path"])
        self.state = Path(registration.split("Queue state at ", 1)[1].strip())
        print(f"fixture={path.name} base={self.base} task={self.commit} builder={self.builder}")

    def command(self, *args, cwd=None, check=True):
        return subprocess.run(
            args, cwd=cwd or self.main, env=self.env,
            text=True, capture_output=True, check=check, timeout=500,
        )

    def git(self, *args, cwd=None):
        return self.command("git", *args, cwd=cwd).stdout.strip()

    def xq(self, *args, check=True):
        return self.command("xq", *args, cwd=self.cwd, check=check)

    def status(self, *args):
        return json.loads(self.xq("status", *args, "--json").stdout)

    def stored_job_id(self, reference):
        state = json.loads((self.state / "state.json").read_text())
        return next(job["id"] for job in state["jobs"] if f"job-{job['sequence']}" == reference)

    def submit(self, *argv):
        print(f"$ (cd {shlex.quote(str(self.cwd))} && xq run --run-timeout 6m -- {shlex.join(argv)})")
        result = self.xq("run", "--run-timeout", "6m", "--", *argv)
        assert self.commit in result.stderr and "excluded" in result.stderr.lower(), result.stderr
        return result.stdout.strip()

    def finish(self, job, outcome, log=True):
        result = self.xq("wait", job, "--timeout", "8m", check=False)
        status = self.status(job)["job"]
        print(json.dumps({"wait_exit": result.returncode, **status}))
        assert status.get("outcome") == outcome, result.stdout + result.stderr
        assert (result.returncode == 0) == (outcome == "succeeded")
        if not log:
            assert not (self.state / "logs" / f"{self.stored_job_id(job)}.log").exists()
            return status
        output = self.xq("logs", job, "--tail", "300").stdout
        write(self.path / f"{job}.txt", output)
        return output

    def restored(self):
        wait_until(lambda: not self.git("for-each-ref", "refs/xcodequeue/jobs"))
        status = self.status()
        assert status["builder"]["health"] == "healthy" and "active_job_id" not in status
        assert self.git("rev-parse", "HEAD", cwd=self.builder) == self.base
        checkout = self.command("git", "symbolic-ref", "-q", "HEAD", cwd=self.builder, check=False)
        assert (checkout.returncode, checkout.stdout.strip()) == (
            (0, "refs/heads/main") if self.mode == "main_worktree" else (1, "")
        )
        assert (self.builder / "Vendor/payload.bin").read_text() == self.pointer
        assert self.git("status", "--porcelain", cwd=self.builder) == ""
        assert self.git("diff", "--", "App/Value.h", cwd=self.task).endswith(
            '+#define PROBE_VALUE @"uncommitted edit"'
        )
        assert (self.main / "local-note").read_text() == "keep me\n"
        self.xq("pause")
        assert self.status()["ready_to_edit"]
        self.xq("resume")
        print("restored original HEAD and pointer, builder clean, task edit kept; ready_to_edit when paused")

    def cancel(self, ticks, argv, expect_block=False):
        job = self.submit(*argv)
        wait_until(lambda: ticks.exists() and ticks.stat().st_size)
        assert self.status(job)["job"]["phase"] == "running"
        assert self.git("rev-parse", "HEAD", cwd=self.builder) == self.commit
        assert (self.builder / "Vendor/payload.bin").read_bytes() == PAYLOAD
        probe_pid = ticks.with_suffix(".pid").read_text().strip()
        stored_id = self.stored_job_id(job)
        launch = (self.state / "logs" / f"{stored_id}.launch").read_text().strip()
        leader_pid, *_ = launch.split()
        print(f"active probe PID {probe_pid}; launch identity {launch}")
        self.xq("cancel", job)
        print(self.finish(job, "cancelled")[-1800:])
        before = ticks.read_bytes()
        time.sleep(3)
        assert before == ticks.read_bytes()
        assert self.command("/bin/ps", "-p", probe_pid, check=False).returncode == 1
        assert self.command("/bin/ps", "-p", leader_pid, check=False).returncode == 1
        print(f"No further ticks over 3s. Probe PID {probe_pid} and leader PID {leader_pid} exited")
        if expect_block:
            status = self.status()["builder"]
            assert status["block_reason"]["code"] == "process_unverified"
            assert self.git("rev-parse", "HEAD", cwd=self.builder) == self.commit
            assert self.git("for-each-ref", "--format=%(refname)", "refs/xcodequeue/jobs") == (
                f"refs/xcodequeue/jobs/{stored_id}"
            )
            recovered = self.xq("recover", check=False)
            assert recovered.returncode != 0
            print(f"blocked builder and retained pin; recover exit={recovered.returncode}: {recovered.stderr.strip()}")
        else:
            self.restored()


def wrapped_bazel(root, env):
    """Run a real failing Swift build, then reuse the builder and warm JVM."""
    repo, task = root / "repo", root / "task"
    repo.mkdir()
    env = dict(env, CFFIXED_USER_HOME=env["HOME"], XQ_TEST_IDLE_TIMEOUT="1s")

    def run(*argv, cwd=repo, expected=0):
        result = subprocess.run(argv, cwd=cwd, env=env, text=True, capture_output=True, timeout=180)
        if result.returncode != expected:
            raise RuntimeError(f"{argv[0]} returned {result.returncode}: {result.stderr[-1000:]}")
        return result.stdout.strip()

    run("git", "init", "-q", "-b", "main")
    run("git", "config", "user.name", "XQ fixture")
    run("git", "config", "user.email", "fixture@example.invalid")
    base = root / "Private.noindex" / "output-base"
    base.parent.mkdir()
    bazel = [root / "bin/bazel", "--ignore_all_rc_files", f"--output_user_root={root / 'cache'}",
             f"--output_base={base}", "--max_idle_secs=60"]
    server = base / "server/server.pid.txt"
    write(repo / ".gitignore", "/bazel-*\n/MODULE.bazel.lock\n")
    write(repo / "MODULE.bazel", 'module(name="fixture")\n')
    write(repo / "WORKSPACE", 'workspace(name="fixture")\n')
    # Put the existing script phase before Sources so Bazel has finished
    # and its client has exited when Swift reports the intentional error.
    sources, script = "A0000000000000000000000C", "A0000000000000000000000D"
    project = PROJECT.replace(f"{sources}, {script}", f"{script}, {sources}")
    project = project.replace("sourcecode.c.objc; path = App.m", "sourcecode.swift; path = main.swift")
    write(repo / "Probe.xcodeproj/project.pbxproj", project)
    write(repo / "Probe.xcodeproj/xcshareddata/xcschemes/Probe.xcscheme", SCHEME)
    write(repo / "Tick.sh", 'set -eu\ncd "$SRCROOT"\n' + shlex.join(list(map(str, bazel))) +
          ' info --nofetch workspace\n')
    write(repo / "Tests.m", "")
    write(repo / "main.swift", 'print("base")\n')
    run("git", "add", ".")
    run("git", "commit", "-qm", "Initial project")
    original = run("git", "rev-parse", "HEAD")
    run("git", "worktree", "add", "-qb", "feature", task)
    run("xq", "init")
    builder = Path(json.loads(run("xq", "status", "--json"))["builder"]["path"])
    build = ["/bin/zsh", "-fc", '"$@"; exit $?', "build", "/usr/bin/xcodebuild",
             "-project", "Probe.xcodeproj", "-scheme", "Probe", "-derivedDataPath", root / "DerivedData",
             "-destination", "generic/platform=iOS Simulator", "SWIFT_VERSION=5.0",
             "XQ19_TICKS=1", "build-for-testing"]
    try:
        pid = None
        for source, expected in [("XQMissingView()", 65), ('print("fixed")', 0)]:
            write(task / "main.swift", source + "\n")
            run("git", "commit", "-qam", source, cwd=task)
            job = run("xq", "run", "--run-timeout", "2m", "--", *build, cwd=task)
            run("xq", "wait", job, "--timeout", "150s", expected=int(expected != 0))
            status = json.loads(run("xq", "status", job, "--json"))["job"]
            output = run("xq", "logs", job, "--tail", "2000")
            write(root / f"{job}.txt", output)
            assert status["outcome"] == ("failed" if expected else "succeeded"), status
            assert status["exit_code"] == expected and not status.get("diagnostic"), status
            assert "verified idle Bazel server" in output
            if expected:
                assert "cannot find 'xqmissingview' in scope" in output.lower()
            assert json.loads(run("xq", "status", "--json"))["builder"]["health"] == "healthy"
            assert run("git", "rev-parse", "HEAD", cwd=builder) == original
            current = server.read_text().strip()
            assert current and (pid is None or pid == current)
            pid = current
            print(f"{job}: {status['outcome']} ({expected}), builder restored, original JVM running")
        wait_until(lambda: not run("git", "for-each-ref", "refs/xcodequeue/jobs"))
    finally:
        if server.exists():
            run(*bazel, "shutdown", cwd=builder)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--xq", type=Path, required=True)
    parser.add_argument("--git-lfs", type=Path)
    parser.add_argument("--bazel", type=Path)
    parser.add_argument("--wrapped-bazel-only", action="store_true",
                        help="use real Xcode and persistent Bazel without Git LFS or a booted simulator")
    parser.add_argument("--developer-dir", default="/Applications/Xcode-27.3.0-Beta.2.app/Contents/Developer")
    args = parser.parse_args()
    if args.wrapped_bazel_only and not args.bazel:
        parser.error("--wrapped-bazel-only requires --bazel")
    if not args.wrapped_bazel_only and not args.git_lfs:
        parser.error("--git-lfs is required for the full fixture")
    root = Path(tempfile.mkdtemp(prefix="xq19-")).resolve()
    print(f"private fixture root (retained for inspection): {root}")
    home, bin_dir, tmp = (root / name for name in ("home", "bin", "tmp"))
    for directory in (home, bin_dir, tmp):
        directory.mkdir()
    for name in ("xq", "git_lfs", "bazel"):
        if source := getattr(args, name):
            (bin_dir / name.replace("_", "-")).symlink_to(source.resolve())
    write(bin_dir / "steve", STEVE)
    (bin_dir / "steve").chmod(0o700)
    env = {
        "HOME": str(home), "TMPDIR": str(tmp),
        "PATH": f"{bin_dir}:/usr/bin:/bin:/usr/sbin:/sbin",
        "GIT_CONFIG_NOSYSTEM": "1", "LANG": "en_US.UTF-8",
        "DEVELOPER_DIR": args.developer_dir, "LOGNAME": os.environ["LOGNAME"],
        "USER": os.environ["USER"],
    }
    if args.wrapped_bazel_only:
        wrapped_bazel(root, env)
        return
    simctl = ["/usr/bin/xcrun", "simctl"]
    device = subprocess.check_output(
        [*simctl, "create", f"XQ-19 disposable {root.name}", "iPhone 17",
         "com.apple.CoreSimulator.SimRuntime.iOS-27-3"],
        env=env, text=True,
    ).strip()
    print(f"disposable simulator={device}; only this UUID is used and deleted")
    try:
        for mode in ("dedicated", "main_worktree"):
            f = Fixture(root / f"{mode}-cached", mode, True, env)
            vendor_log = f.finish(f.submit("/usr/bin/shasum", "-a", "256", "../Vendor/payload.bin"), "succeeded")
            assert f"{OID}  ../Vendor/payload.bin" in vendor_log
            print(vendor_log.strip())
            f.restored()

            xcode = ["/usr/bin/xcodebuild", "-project", "Probe.xcodeproj", "-scheme", "Probe",
                     "-derivedDataPath", str(f.path / "DerivedData")]
            build = [*xcode, "-destination", "generic/platform=iOS Simulator", "build"]
            cold = f.finish(f.submit(*build), "succeeded")
            warm = f.finish(f.submit(*build), "succeeded")
            assert "** BUILD SUCCEEDED **" in cold and "** BUILD SUCCEEDED **" in warm
            print("CompileC phase count (cold/warm):", cold.count("\nCompileC"), warm.count("\nCompileC"))
            test = f.finish(f.submit(*xcode, "-destination", f"platform=iOS Simulator,id={device}",
                                     "-parallel-testing-enabled", "NO", "test"), "succeeded")
            assert "testUsesLocalCommit]' passed" in test and "** TEST SUCCEEDED **" in test, test
            f.restored()

            ticks = f.path / "xcode-ticks"
            f.cancel(ticks, [*build, f"XQ19_TICKS={ticks}"])
            assert "** BUILD SUCCEEDED **" in f.finish(f.submit(*build), "succeeded")
            f.restored()
            # Repeat with direct argv and an option value containing spaces in both modes.
            literal = 'spaces "quotes" $HOME; *'
            for _ in range(2):
                result = f.finish(f.submit("steve", "generate", literal, ""), "succeeded")
                assert f"cwd={f.builder / 'App'}" in result and f"argv=<{literal}>\nargv=<>" in result
                print(result.strip())
            if args.bazel:
                output_base = f.path / "BazelOutput"
                bazel = ["bazel", "--batch", "--ignore_all_rc_files",
                         f"--output_user_root={root / 'bazel-user'}", f"--output_base={output_base}"]
                for key, expected in (("workspace", f.builder / "App"), ("output_base", output_base)):
                    result = f.finish(f.submit(*bazel, "info", "--noenable_bzlmod", key), "succeeded")
                    assert str(expected) in result.splitlines()
                    print(result.strip())
                f.finish(f.submit(*bazel, "build", "--noenable_bzlmod", "--symlink_prefix=/", "//:probe"),
                         "succeeded")
                products = list(output_base.glob("execroot/xq19/bazel-out/*/bin/probe.txt"))
                assert len(products) == 1 and products[0].read_text() == "xq19\n"
                print(f"Bazel target //:probe produced {products[0]}")
                f.restored()

            missing = Fixture(root / f"{mode}-missing", mode, False, env)
            job = missing.submit("/usr/bin/touch", str(missing.path / "must-not-launch"))
            failed = missing.finish(job, "failed", log=False)
            assert failed["diagnostic"]["code"] == "assets_missing" and "started_at" not in failed
            assert any(
                asset["code"] == "missing_lfs_object" and asset["object_id"] == OID
                and asset["path"] == "Vendor/payload.bin" for asset in failed["asset_diagnostics"]
            ), failed
            assert not (missing.path / "must-not-launch").exists() and not missing.object.exists()
            missing.restored()
            if mode == "dedicated":
                ticks = f.path / "steve-ticks"
                f.cancel(ticks, ["steve", "build", str(ticks)], expect_block=True)
            elif args.bazel:
                ticks = f.path / "bazel-ticks"
                f.cancel(ticks, [*bazel, "build", "--noenable_bzlmod", "--symlink_prefix=/",
                                 f"--define=XQ19_TICKS={ticks}", "//:cancel_probe"], expect_block=True)
    finally:
        subprocess.run([*simctl, "shutdown", device], env=env, capture_output=True)
        subprocess.run([*simctl, "delete", device], env=env, check=True)


if __name__ == "__main__":
    main()
