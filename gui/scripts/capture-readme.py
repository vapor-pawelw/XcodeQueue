#!/usr/bin/env python3
"""Capture the built macOS app with example data. Never sets up a real queue.

Build with gui/scripts/build-app.sh release first. The terminal needs macOS
Accessibility and Screen Recording access. Review gui/build/readme before
publishing the images. Requires Python 3.9+, Xcode and a graphical session.
"""

from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import plistlib
import shutil
import subprocess
import tempfile
import time
import uuid


GUI = Path(__file__).resolve().parents[1]
APP = GUI / "build/XcodeQueue.app"
OUTPUT = GUI / "build/readme"
OFFLINE = "feature/ATL-1032-offline-saved-routes"
SEARCH = "fix/ATL-1023-empty-search-suggestions"
MAPS = "feature/map-tiles"
ALIASES = {OFFLINE: "Offline route planning", SEARCH: "Place search suggestions", MAPS: "Offline map downloads"}
XCODE = ["xcodebuild", "-scheme", "Atlas", "-configuration", "Debug", "-destination", "platform=macOS", "test"]
BAZEL = ["bazel", "test", "//Search:Tests"]
BUILDER = "/Users/example/Builders/Atlas"


def queue(scene):
    """Use one coherent sample project across the single, pool and history views."""
    pool = scene == "pool"
    history = scene == "branches"
    now = datetime.now(timezone.utc)

    def stamp(seconds):
        return (now - timedelta(seconds=seconds)).strftime("%Y-%m-%dT%H:%M:%SZ")

    jobs = []

    def add(branch, sha, argv, status, seconds, title="", description=""):
        sequence = len(jobs) + 1
        ago = 60 * (11 - sequence) if status not in ("running", "queued") else 0
        job = dict(id=f"job-{sequence}", sequence=sequence, branch=branch, commit=sha.ljust(40, "0"),
                   source_path="/Users/example/Projects/Atlas", argv=argv,
                   admitted_at=stamp(ago + seconds), queue_seconds=seconds if status == "queued" else 0)
        if title:
            job["title"] = title
        if description:
            job["description"] = description
        if branch in ALIASES:
            job["branch_label"] = ALIASES[branch]
        if status != "queued":
            job.update(started_at=job["admitted_at"], claimed_at=job["admitted_at"], run_seconds=seconds)
        if status in ("queued", "running"):
            job.update(phase=status)
            if status == "running":
                job.update(last_output_at=stamp(0), isolated=pool)
        else:
            job.update(outcome=status, exit_code=0 if status == "succeeded" else 1,
                       exited_at=stamp(ago), finished_at=stamp(ago))
        jobs.append(job)

    add("main", "a1f326e0", ["xcodebuild", "-scheme", "Atlas", "build"], "succeeded", 28, "Build Atlas for iOS")
    add(OFFLINE, "d2da8976", ["bazel", "test", "//Routes:Tests"], "succeeded", 6, "Check the route cache")
    add("main", "a1f326e0", ["swift", "test"], "succeeded", 5)
    add(OFFLINE, "87072086", ["swift", "test", "--filter", "RouteTests"], "failed", 2,
        "Test distance rounding", "Check the switch from meters to kilometers on saved routes.")
    add(OFFLINE, "413ec562", XCODE, "succeeded" if history else "running", 23,
        "Test saved routes offline", "Check that saved trips still open after the network drops.")
    # Show the branch-first fallback alongside named jobs.
    add(SEARCH, "68b66709", BAZEL, "succeeded" if history else "running" if pool else "queued", 14)
    add(MAPS, "59a6236a", ["swift", "build", "-c", "release"], "succeeded" if history else "queued", 6)
    result = dict(schema_version=2 if pool else 1, paused=False, ready_to_edit=False, jobs=jobs,
                  builder=dict(mode="dedicated_pool" if pool else "dedicated", path=BUILDER, health="healthy"))
    if history:
        add(SEARCH, "c2986ad2", BAZEL, "succeeded", 9, "Check recent searches")
        add(MAPS, "dac885a3", ["swift", "test", "--filter", "MapTiles"], "succeeded", 5, "Test downloaded tiles")
        add(OFFLINE, "c464541a", XCODE, "succeeded", 35, "Verify the distance fix",
            "Check that cached routes use the new rounding rule.")
    elif not pool:
        result.update(active_job_id="job-5")
    if pool:
        result.update(guarded_abort=True, active_job_ids=["job-5", "job-6"], builders=[
            dict(id="slot-1", path=BUILDER, health="healthy", checkout_verified=False, active_job_id="job-5"),
            dict(id="slot-2", path=BUILDER + "-2", health="healthy", checkout_verified=False, active_job_id="job-6"),
        ])
    return result


def examples(root):
    # The fixture only provides status and logs. No submitted command runs.
    helper = root / "xq"
    helper.write_text('''#!/bin/sh
cd "$(dirname "$0")" || exit 1
case "$1" in
  status) cat queue.json ;;
  logs) case "$2" in
    job-4) cat failed.log ;;
    job-5) cat running.log ;;
    job-10) cat completed.log ;;
    *) echo "Build complete." ;;
  esac ;;
  *) exit 1 ;;
esac
''')
    helper.chmod(0o700)
    tests = ["Keep stops in order", "Ignore empty waypoints", "Show kilometers", "Keep accents in place names",
             "Preserve round trips", "Walk to the lake", "Find a transfer stop", "Start downtown", "Reverse a route",
             "Load trips from disk", "Handle an empty route list", "Keep the arrival time", "Restore the last waypoint",
             "Cache map thumbnails", "Show offline directions", "Open a saved trip without a connection"]
    log = ['◇ Test run started.', '◇ Suite "Saved routes" started.']
    for i, test in enumerate(tests):
        log.extend([f'◇ Test "{test}" started.', f'✔ Test "{test}" passed after 0.0{i + 1:02d} seconds.'])
    (root / "running.log").write_text("\n".join(log[:-1]) + "\n")
    log.extend(['✔ Suite "Saved routes" passed after 0.154 seconds.', '✔ Test run with 15 tests passed.'])
    (root / "completed.log").write_text("\n".join(log[:2] + log[4:]) + "\n")
    (root / "failed.log").write_text('''Building for debugging...
[1/5] Write sources
[3/5] Compiling Atlas Routes.swift
[4/5] Emitting module Atlas
[5/5] Linking AtlasPackageTests
Build complete! (1.42s)
◇ Test run started.
◇ Suite "Route distance" started.
◇ Test "Show meters under one kilometer" started.
✔ Test "Show meters under one kilometer" passed after 0.001 seconds.
◇ Test "Round at one kilometer" started.
✘ Test "Round at one kilometer" recorded an issue at Routes.swift:48:9:
  Expectation failed: (label → "1000 m") == "1 km"
✘ Test "Round at one kilometer" failed after 0.002 seconds with 1 issue.
◇ Test "Show tenths of a kilometer" started.
✘ Test "Show tenths of a kilometer" recorded an issue at Routes.swift:55:9:
  Expectation failed: (label → "1.0 km") == "1.1 km"
✘ Test "Show tenths of a kilometer" failed after 0.001 seconds with 1 issue.
✘ Suite "Route distance" failed after 0.004 seconds with 2 issues.
✘ Test run with 3 tests in 1 suite failed after 0.004 seconds with 2 issues.
''')


@contextmanager
def launch(root, binary, appearance, scene):
    home = root / f"{appearance}-{scene}"
    home.mkdir()
    env = dict(HOME=str(home), CFFIXED_USER_HOME=str(home), TMPDIR=str(root),
               PATH="/usr/bin:/bin:/usr/sbin:/sbin", GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_NOSYSTEM="1")
    if scene != "setup":
        (root / "queue.json").write_text(json.dumps(queue(scene)))
        env.update(XQ_CLI_PATH=str(root / "xq"), XQ_REPOSITORY=str(root / "Projects/Atlas"))
    args = [binary, "-AppleLanguages", "(en)", "-AppleInterfaceStyle", appearance,
            "-NSRequiresAquaSystemAppearance", "YES" if appearance == "Light" else "NO",
            "-NSQuitAlwaysKeepsWindows", "NO", "-XQGroupHistoryByBranch", "YES" if scene == "branches" else "NO"]
    proc = subprocess.Popen(args, cwd=root, env=env)
    try:
        yield proc
    finally:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()


def capture(root, proc, appearance, scene):
    def ax(key, action):
        if proc.poll() is not None:
            raise RuntimeError("The screenshot app quit")
        return subprocess.check_output([root / "ax", str(proc.pid), key, action], text=True, timeout=6).strip()

    def await_value(key, action="exists", expected="yes"):
        for _ in range(60):
            if ax(key, action) == expected:
                return
            time.sleep(0.15)
        raise RuntimeError(f"Timed out waiting for {key} {action}. Check Accessibility access.")

    def perform(key, action):
        await_value(key)
        if ax(key, action) != "ok":
            raise RuntimeError(f"Could not perform {action} on {key}")

    def save(name):
        time.sleep(0.65)  # Let AppKit settle the resize, selection and log layout.
        window = ax("-", "window-id")
        if not window.isdigit():
            raise RuntimeError("No visible app window")
        path = root / f"{name}-{appearance.lower()}.png"
        subprocess.run(["screencapture", "-x", "-o", "-l" + window, path], check=True)
        print(f"Captured {path.name}", flush=True)

    if scene == "setup":
        await_value("setup-repository")
        await_value("-", "size:880,606", "ok")
        perform("setup-repository", "set:Projects/Atlas")
        for client in ("claude", "codex", "opencode"):
            key = "setup-client-" + client
            if ax(key, "value") != "1":
                perform(key, "click")
            await_value(key, "value", "1")
        await_value("setup-continue", "enabled", "true")
        save("setup")
        return
    await_value("job-row-job-5")
    # Leave room for the menu bar and Dock on smaller displays so AppKit
    # doesn't clamp the light and dark screenshots to different heights.
    await_value("-", "size:1056,710", "ok")
    if scene == "branches":
        perform("job-row-job-10", "select")
    elif scene == "pool":
        await_value("job-row-job-6")
    await_value("selected-job-reference", "value", "job-10" if scene == "branches" else "job-5")
    await_value("log-find")
    save(scene)
    if scene == "queue":
        perform("job-row-job-4", "select")
        await_value("selected-job-reference", "value", "job-4")
        perform("log-find", "click")
        perform("log-find-field", "set:Expectation failed")
        await_value("log-find-result")
        save("find")


def main():
    if not APP.is_dir():
        raise SystemExit("Run gui/scripts/build-app.sh release first.")
    with tempfile.TemporaryDirectory(prefix="xq-readme.") as directory:
        root = Path(directory).resolve()
        app = root / APP.name
        subprocess.run(["ditto", APP, app], check=True)
        # Separate bundle ID and disposable home keep the operator's settings intact.
        plist = app / "Contents/Info.plist"
        settings = plistlib.loads(plist.read_bytes())
        settings["CFBundleIdentifier"] = f"dev.xcodequeue.readme.{uuid.uuid4().hex}"
        plist.write_bytes(plistlib.dumps(settings))
        subprocess.run(["codesign", "--force", "--sign", "-", app], check=True)
        subprocess.run(["swiftc", GUI / "scripts/ax-helper.swift", "-o", root / "ax"], check=True)
        subprocess.run(["git", "init", "-q", "-b", "main", root / "Projects/Atlas"], check=True)
        examples(root)
        for appearance in ("Light", "Dark"):
            for scene in ("queue", "branches", "pool", "setup"):
                with launch(root, app / "Contents/MacOS/XQueueGUI", appearance, scene) as proc:
                    capture(root, proc, appearance, scene)
        OUTPUT.mkdir(parents=True, exist_ok=True)
        for path in root.glob("*.png"):
            shutil.copyfile(path, OUTPUT / path.name)
    print(f"Review the captures in {OUTPUT} before copying them to docs/images.")


if __name__ == "__main__":
    main()
