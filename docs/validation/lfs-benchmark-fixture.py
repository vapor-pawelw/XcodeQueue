#!/usr/bin/env python3
"""Exercise the queue benchmark with disposable, locally seeded LFS fixtures."""

import argparse
import csv
import hashlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import subprocess
import sys
import tempfile


BENCHMARK = Path(__file__).with_name("lfs-benchmark.py").resolve()
VERIFY = '''import hashlib
import json
from pathlib import Path
import sys

assert sys.argv[2:] == ["two words", "--literal-flag"]
assert Path("App").is_dir() and Path("App/source.txt").read_text() == "task\\n"
for path, digest in json.loads(Path(sys.argv[1]).read_text()).items():
    assert hashlib.sha256(Path(path).read_bytes()).hexdigest() == digest, path
'''


def run(env, cwd, *argv, check=True):
    return subprocess.run(argv, env=env, cwd=cwd, text=True, capture_output=True, check=check)


def fixture(root, xq, count, repeats, scope_names):
    home, repo, task = (root / name for name in ("home", "repo", "task"))
    home.mkdir(parents=True)
    repo.mkdir()
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    env.update(HOME=str(home), XDG_CONFIG_HOME=str(home / ".config"), TMPDIR=str(root),
               GIT_CONFIG_NOSYSTEM="1")

    def git(*argv, cwd=repo):
        return run(env, cwd, "git", *argv).stdout.strip()

    git("init", "-qb", "main")
    git("config", "user.name", "XQ-26")
    git("config", "user.email", "xq26@example.invalid")
    git("config", "core.hooksPath", os.devnull)
    for action in ("process", "smudge", "clean"):
        git("config", "filter.lfs." + action, "")
    git("config", "filter.lfs.required", "false")
    (repo / "App").mkdir()
    (repo / "App/source.txt").write_text("base\n")
    (repo / ".gitattributes").write_text("*.bin filter=lfs diff=lfs merge=lfs -text\n")
    for i in range(4096 if count else 0):
        path = repo / f"Sources/group-{i % 64:02}/file-{i:05}.txt"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(f"source file {i}\n")

    assets = {}
    for i in range(count):
        path = f"Vendor/group-{i % 64:02}/asset-{i:05}.bin"
        payload = i.to_bytes(8, "little") + bytes(4088)
        oid = hashlib.sha256(payload).hexdigest()
        obj = repo / ".git/lfs/objects" / oid[:2] / oid[2:4] / oid
        obj.parent.mkdir(parents=True, exist_ok=True)
        obj.write_bytes(payload)
        pointer = f"version https://git-lfs.github.com/spec/v1\noid sha256:{oid}\nsize 4096\n".encode()
        filename = repo / path
        filename.parent.mkdir(parents=True, exist_ok=True)
        filename.write_bytes(pointer)
        assets[path] = (oid, hashlib.sha256(pointer).hexdigest(), obj)

    git("add", ".")
    git("commit", "-qm", "base")
    original = git("rev-parse", "HEAD")
    git("worktree", "add", "-qb", "task", str(task))
    (task / "App/source.txt").write_text("task\n")
    git("commit", "-qam", "task", cwd=task)
    assert git("rev-parse", "HEAD", cwd=task) != original
    run(env, task, xq, "init")
    original_config = (repo / ".git/config").read_bytes()
    doctor = json.loads(run(env, task, xq, "doctor", "--json").stdout)
    builder, state = Path(doctor["builder"]["path"]), Path(doctor["state_dir"])
    config = state / "lfs-required-paths"
    verifier, manifest = root / "verify.py", root / "digests.json"
    verifier.write_text(VERIFY)

    for label in scope_names:
        selected = {"all": count, "explicit-32": 32, "explicit-16000": 16000, "bad": 3}[label]
        paths = list(assets)[:selected]
        if label == "all":
            config.unlink(missing_ok=True)
        else:
            config.write_text("\n".join(paths) + "\n")
        if label == "bad":
            assets[paths[1]][2].write_bytes(bytes([255]) * 4096)
            assets[paths[2]][2].unlink()
        required = set(paths)
        manifest.write_text(json.dumps({name: oid if name in required else pointer
                                        for name, (oid, pointer, _) in assets.items()}))
        measurement = run(env, task, sys.executable, str(BENCHMARK), "--xq", xq,
                          "--runs", str(repeats), "--timeout-seconds", "300", "--",
                          sys.executable, "-I", str(verifier), str(manifest), "two words", "--literal-flag", check=False)
        print(f"# {label}, {count} LFS paths", flush=True)
        print(measurement.stdout, end="", flush=True)
        report = re.search(r"Private benchmark files are in (.+)", measurement.stderr)
        assert report, measurement.stderr
        private_dir = Path(report[1])
        rows = list(csv.DictReader(io.StringIO(measurement.stdout)))
        if label == "bad":
            assert measurement.returncode == 1 and len(rows) == 1, measurement.stderr
            assert rows[0]["outcome"] == "failed" and rows[0]["child_s"] == ""
            failed = json.loads((private_dir / "1-status.stdout").read_text())["job"]
            assert "started_at" not in failed
            assert {(d["code"], d["path"], d["object_id"]) for d in failed["asset_diagnostics"]} == {
                ("invalid_lfs_object", paths[1], assets[paths[1]][0]),
                ("missing_lfs_object", paths[2], assets[paths[2]][0]),
            }
        else:
            assert measurement.returncode == 0 and len(rows) == repeats, measurement.stderr
            assert all(row["outcome"] == "succeeded" and row["lfs_preflight_s"] for row in rows)
        assert all(row["builder_health"] == "healthy" and row["checkout_s"] and row["restoration_s"] for row in rows)
        assert git("rev-parse", "HEAD", cwd=builder) == original
        assert git("status", "--porcelain", cwd=builder) == ""
        assert (repo / ".git/config").read_bytes() == original_config

    if not count:
        timed_out = run(env, task, sys.executable, str(BENCHMARK), "--xq", xq,
                        "--runs", "2", "--timeout-seconds", "1", "--",
                        "/bin/sleep", "3", check=False)
        assert timed_out.returncode == 124, timed_out.stderr
        rows = list(csv.DictReader(io.StringIO(timed_out.stdout)))
        assert len(rows) == 1 and rows[0]["outcome"] == "unfinished"
        assert rows[0]["restoration_s"] == rows[0]["queue_total_s"] == ""
        # A client timeout stops sampling. The admitted job still runs and
        # restores the builder normally after the client exits.
        run(env, task, xq, "wait", f"job-{repeats + 1}", "--timeout", "10s")
        assert git("status", "--porcelain", cwd=builder) == ""
        assert git("rev-parse", "HEAD", cwd=builder) == original

        outside = run(env, home, sys.executable, str(BENCHMARK), "--xq", xq,
                      "--", "/usr/bin/true", check=False)
        assert outside.returncode == 1 and "failed xq doctor" in outside.stderr
        assert len(outside.stdout.splitlines()) == 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--xq", type=lambda value: str(Path(value).resolve()), required=True)
    parser.add_argument("--runs", type=int, default=3)
    parser.add_argument("--case", choices=("large", "safety", "all"), default="all")
    args = parser.parse_args()
    if args.runs < 1:
        parser.error("--runs must be positive")
    elapsed = runpy.run_path(str(BENCHMARK))["elapsed"]
    assert elapsed("2026-12-11T22:08:48.69232+00:00", "2026-12-11T22:08:49Z") == 0.30768
    assert elapsed("2026-12-11T22:08:48.1Z", "2026-12-11T22:08:48.432198765Z") == 0.332198
    with tempfile.TemporaryDirectory(prefix="xq26-fixture-") as temp:
        root = Path(temp)
        if args.case in {"large", "all"}:
            fixture(root / "large", args.xq, 20866, args.runs, ("all", "explicit-32", "explicit-16000"))
        if args.case in {"safety", "all"}:
            fixture(root / "bad", args.xq, 4, args.runs, ("bad",))
            fixture(root / "plain", args.xq, 0, args.runs, ("all",))


if __name__ == "__main__":
    main()
