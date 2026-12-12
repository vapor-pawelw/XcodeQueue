#!/usr/bin/env python3
"""Compare serial and concurrent Xcode builds in a temporary Git LFS repository."""

import argparse
import csv
from datetime import datetime
import json
import os
from pathlib import Path
import re
import runpy
import shutil
import subprocess
import sys
import tempfile
import time


# Use the existing tiny project, local LFS object and linked task worktree.
# Loading the fixture definitions does not run its simulator or Bazel checks.
fixture = runpy.run_path(str(Path(__file__).with_name("target-mac-fixture.py")))
BUILD = r'''set -eu
test "$(cat Value.h)" = "#define PROBE_VALUE @\"$1\""
test "$(cat PrivateInput.txt)" = "$1"
test "$(/usr/bin/shasum -a 256 ../Vendor/payload.bin | /usr/bin/cut -d ' ' -f 1)" = "$2"
base="${XQ_SLOT_OUTPUT_DIR:-$3}"
printf 'Probe %s %s\n' "$1" "${XQ_BUILDER_SLOT:-single}"
exec /usr/bin/xcodebuild -project Probe.xcodeproj -scheme Probe \
  -destination 'generic/platform=iOS Simulator' \
  -derivedDataPath "$base/DerivedData" -clonedSourcePackagesDirPath "$base/SourcePackages" \
  -disablePackageRepositoryCache CODE_SIGNING_ALLOWED=NO build'''


def timestamp(text):
    # Python 3.9 accepts only 3 or 6 fractional digits.
    text = re.sub(r"\.(\d+)Z$", lambda m: "." + m[1][:6].ljust(6, "0") + "Z", text)
    return datetime.fromisoformat(text.replace("Z", "+00:00"))


def verify_restoration(probe):
    fixture["wait_until"](lambda: not probe.git("for-each-ref", "refs/xcodequeue/jobs"))
    queue = probe.status()
    assert queue["ready_to_edit"] and queue["builder"]["health"] == "healthy", queue["builder"]
    for slot in queue.get("builders", [queue["builder"]]):
        builder = Path(slot["path"])
        assert probe.git("rev-parse", "HEAD", cwd=builder) == probe.base
        assert probe.git("status", "--porcelain", cwd=builder) == ""
        assert (builder / "Vendor/payload.bin").read_text() == probe.pointer
    assert probe.git("rev-parse", "HEAD", cwd=probe.task) == probe.commit
    assert probe.git("rev-parse", "HEAD") == probe.base
    assert (probe.main / "local-note").read_text() == "keep me\n"
    assert (probe.cwd / "Value.h").read_text() == '#define PROBE_VALUE @"later"\n'
    assert (probe.cwd / "PrivateInput.txt").read_text() == "later\n"
    assert probe.object.read_bytes() == fixture["PAYLOAD"]


def build_pair(probe, parallel):
    probe.xq("pause")
    pending = {}
    for label in ("Revision-A", "Revision-B"):
        (probe.cwd / "Value.h").write_text(f'#define PROBE_VALUE @"{label}"\n')
        (probe.cwd / "PrivateInput.txt").write_text(label + "\n")
        flags = ["--isolated"] if parallel else []
        job = probe.xq("run", "--snapshot", "--include", "App/PrivateInput.txt",
                       "--run-timeout", "3m", *flags, "--", "/bin/sh", "-c", BUILD,
                       "Probe.sh", label, fixture["OID"], str(probe.path / label))
        pending[job.stdout.strip()] = label
    assert len(pending) == 2
    # Neither task should see edits made after admission.
    (probe.cwd / "Value.h").write_text('#define PROBE_VALUE @"later"\n')
    (probe.cwd / "PrivateInput.txt").write_text("later\n")
    start = time.monotonic()
    probe.xq("resume")
    for job in pending:
        result = probe.xq("wait", job, "--timeout", "4m", check=False)
        if result.returncode:
            raise RuntimeError(f"{job} did not succeed. {result.stdout} {result.stderr}")
    wall = time.monotonic() - start
    probe.xq("pause")
    jobs = []
    slots = set()
    for job, label in pending.items():
        status = probe.status(job)["job"]
        log = probe.xq("logs", job, "--tail", "3000").stdout
        (probe.path / f"{job}.txt").write_text(log)
        assert status["outcome"] == "succeeded" and "** BUILD SUCCEEDED **" in log
        match = re.search(rf"^Probe {label} (single|slot-[12])$", log, re.MULTILINE)
        assert match is not None, job
        slots.add(match[1])
        jobs.append(status)
    assert slots == ({"slot-1", "slot-2"} if parallel else {"single"}), slots
    assert jobs[0]["commit"] != jobs[1]["commit"]
    end = min(timestamp(job["exited_at"]) for job in jobs)
    begin = max(timestamp(job["started_at"]) for job in jobs)
    overlap = max(0.0, (end - begin).total_seconds())
    assert (overlap > 0) == parallel, (parallel, overlap)
    verify_restoration(probe)
    return (*pending, f"{wall:.3f}", f"{overlap:.3f}")


def verify_cleanup(probe, root, preview):
    """Exercise guarded cleanup on this run's private, disposable pool only."""
    outputs = probe.state / "cleanup-outputs"
    assert outputs.resolve().is_relative_to(root / "home")
    expected = {outputs / "slot-1", outputs / "slot-2"}
    assert {Path(entry["path"]).resolve() for entry in preview["entries"]} == expected
    assert preview["estimated_bytes"] > 0 and not preview["failures"]
    before = probe.status()["jobs"]
    last = before[-1]["id"]
    log = probe.xq("logs", last).stdout
    assert "** BUILD SUCCEEDED **" in log

    # Approving yesterday's list must never delete today's extra output.
    marker = outputs / "slot-2" / "new-output"
    with marker.open("x") as f:
        f.write("Created after preview\n")
    stale = probe.xq("clean", "--apply", "--json", "--if-preview",
                     preview["preview_token"], check=False)
    assert stale.returncode != 0 and not stale.stdout and marker.is_file(), stale
    assert all((slot / "DerivedData").is_dir() for slot in expected)
    current = json.loads(probe.xq("clean", "--json").stdout)
    assert current["preview_token"] != preview["preview_token"]
    assert {Path(entry["path"]).resolve() for entry in current["entries"]} == expected
    result = json.loads(probe.xq("clean", "--apply", "--json", "--if-preview",
                                current["preview_token"]).stdout)
    assert result["applied"] and not result["failures"]
    assert all(not slot.exists() for slot in expected)
    assert not json.loads(probe.xq("clean", "--json").stdout)["entries"]
    assert probe.status()["jobs"] == before and probe.xq("logs", last).stdout == log
    verify_restoration(probe)
    print("Stale preview refused. Fresh preview removed both test outputs and kept job history.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--xq", default="xq", help="path to the standalone command")
    parser.add_argument("--git-lfs", default="git-lfs", help="path to Git LFS")
    parser.add_argument("--developer-dir", default=os.environ.get("DEVELOPER_DIR"))
    parser.add_argument("--runs", type=int, default=2, help="pairs per mode")
    parser.add_argument("--verify-cleanup", action="store_true",
                        help="check stale preview refusal, then clean only this test's pool outputs")
    args = parser.parse_args()
    if not __debug__ or args.runs < 1:
        parser.error("run with Python assertions enabled and a positive --runs value")
    tools = {"xq": shutil.which(args.xq), "git-lfs": shutil.which(args.git_lfs)}
    for name, path in tools.items():
        if not path:
            parser.error(f"{name} must be an executable on PATH or supplied by --{name}")
    root = Path(tempfile.mkdtemp(prefix="xq-parallel-")).resolve()
    print(f"Retaining private fixture and logs in {root}", flush=True)
    for name in ("bin", "home", "tmp"):
        (root / name).mkdir()
    for name, path in tools.items():
        (root / "bin" / name).symlink_to(Path(path).resolve())
    env = {
        "HOME": str(root / "home"), "TMPDIR": str(root / "tmp"),
        "PATH": f"{root}/bin:/usr/bin:/bin:/usr/sbin:/sbin",
        "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "LANG": "en_US.UTF-8",
        "XQ_TEST_IDLE_TIMEOUT": "400ms", "XQ_TEST_POLL_INTERVAL": "80ms",
    }
    for name in ("USER", "LOGNAME"):
        if name in os.environ:
            env[name] = os.environ[name]
    if args.developer_dir:
        env["DEVELOPER_DIR"] = args.developer_dir
    subprocess.run(["/usr/bin/xcodebuild", "-version"], env=env, cwd=root, check=True, timeout=30)
    probe = fixture["Fixture"](root / "builds", "dedicated", True, env)
    print(probe.git("lfs", "version"))
    with (root / "summary.csv").open("w", newline="") as output:
        writer = csv.writer(output)
        writer.writerow(["mode", "pair", "first_job", "second_job", "wall_s", "overlap_s"])
        for mode in ("serial", "pool"):
            if mode == "pool":
                probe.xq("init", "--builder-pool")
                assert probe.status()["builder"]["mode"] == "dedicated_pool"
            for n in range(1, args.runs + 1):
                row = [mode, n, *build_pair(probe, mode == "pool")]
                writer.writerow(row)
                output.flush()
                print(*row, flush=True)
    preview = json.loads(probe.xq("clean", "--json").stdout)
    assert not preview["applied"]
    print(f"Cleanup preview estimated {preview['estimated_bytes']} bytes.")
    if args.verify_cleanup:
        verify_cleanup(probe, root, preview)
    print(f"Both worktrees restored. Timing data in {root / 'summary.csv'}")


if __name__ == "__main__":
    main()
