#!/usr/bin/env python3
"""Measure repeated builds through an already registered XcodeQueue queue."""

import argparse
import csv
from datetime import datetime
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time


FIELDS = (
    "run", "series", "outcome", "builder_health", "lfs_scope", "queue_wait_s",
    "checkout_s", "lfs_preflight_s", "child_s", "restoration_s", "queue_total_s",
    "client_wall_s",
)


def positive_int(value):
    n = int(value)
    if n < 1:
        raise argparse.ArgumentTypeError("must be a positive integer")
    return n


def arguments(argv):
    parser = argparse.ArgumentParser(usage="%(prog)s [options] -- PROGRAM [ARG ...]",
                                     description=__doc__)
    parser.add_argument("--xq", default="xq", help="xq binary name or path")
    parser.add_argument("--runs", type=positive_int, default=3, help="run count (default: 3)")
    parser.add_argument("--timeout-seconds", type=positive_int, default=7200,
                        help="client wait limit per job (default: 7200)")
    if "--" in argv:
        split = argv.index("--")
        options, command = argv[:split], argv[split + 1:]
    else:
        options, command = argv, []
    args = parser.parse_args(options)
    if not command or not command[0]:
        parser.error("pass the normal build argv after --")
    if args.timeout_seconds > (2**63 - 1) // 10**9:
        parser.error("--timeout-seconds exceeds the xq duration limit")
    args.xq = shutil.which(args.xq)
    if args.xq is None:
        parser.error("xq binary is missing or is not executable")
    return args, command


def invoke(binary, directory, label, *argv):
    stdout = directory / f"{label}.stdout"
    with stdout.open("wb") as out, (directory / f"{label}.stderr").open("wb") as err:
        result = subprocess.run([binary, *argv], stdout=out, stderr=err, check=False)
    return result.returncode, stdout


def read_json(path):
    return json.loads(path.read_bytes())


def elapsed(start, end):
    if not start or not end:
        return None

    def parse_timestamp(value):
        # Go emits variable-width fractional seconds. Older Python's
        # fromisoformat accepts only three or six digits.
        value = re.sub(r"\.(\d+)(?=Z$|[+-]\d{2}:\d{2}$)",
                       lambda match: "." + match[1][:6].ljust(6, "0"), value)
        return datetime.fromisoformat(value.replace("Z", "+00:00"))

    seconds = (parse_timestamp(end) - parse_timestamp(start)).total_seconds()
    return seconds if seconds >= 0 else None


def phase_times(state_dir, job):
    key = f"xq_phase_timing_v1 job={job['id']} admitted_at={job['admitted_at']} "
    pattern = re.compile(re.escape(key) + r"checkout_ns=(\d+) assets_ns=(\d+) restore_ns=(\d+)$")
    for name in ("worker.log", "worker.log.1"):
        try:
            with (state_dir / name).open(encoding="utf-8", errors="replace") as log:
                for line in log:
                    match = pattern.search(line.rstrip("\n"))
                    if match:
                        return tuple(int(ns) / 10**9 if ns != "0" else None for ns in match.groups())
        except FileNotFoundError:
            continue
    return None, None, None


def benchmark(args, command, report_dir, summary):
    code, raw = invoke(args.xq, report_dir, "setup", "doctor", "--json")
    if code != 0:
        raise RuntimeError("The queue failed xq doctor. See setup.stdout and setup.stderr.")
    setup = read_json(raw)
    if setup.get("paused") or setup.get("maintenance_active"):
        raise RuntimeError("The queue is paused or undergoing maintenance.")
    state_dir = Path(setup["state_dir"])
    scope = "explicit" if (state_dir / "lfs-required-paths").exists() else "all"

    for i in range(1, args.runs + 1):
        started = time.monotonic()
        code, raw = invoke(args.xq, report_dir, f"{i}-submit", "run", "--", *command)
        job_id = raw.read_text().strip()
        if code != 0 or not re.fullmatch(r"job-[1-9][0-9]*", job_id):
            raise RuntimeError(f"Submission did not complete successfully. See {i}-submit.stdout and .stderr.")
        wait_code, _ = invoke(args.xq, report_dir, f"{i}-wait", "wait", job_id,
                              "--timeout", f"{args.timeout_seconds}s")
        client_wall = time.monotonic() - started
        code, raw = invoke(args.xq, report_dir, f"{i}-status", "status", job_id, "--json")
        if code != 0:
            raise RuntimeError(f"Could not read the benchmark job. See {i}-status.stderr.")
        job = read_json(raw)["job"]
        health_code, raw = invoke(args.xq, report_dir, f"{i}-doctor", "doctor", "--json")
        health = read_json(raw).get("builder", {}).get("health", "unavailable")
        if health not in {"healthy", "degraded", "blocked"}:
            health = "unavailable"

        outcome = job.get("outcome")
        if outcome not in {"succeeded", "failed", "cancelled", "timed_out"}:
            outcome = "unfinished"
        checkout, lfs, restoration = phase_times(state_dir, job)
        admitted, finished = job["admitted_at"], job.get("finished_at")
        timings = (
            elapsed(admitted, job.get("claimed_at") or finished), checkout, lfs,
            elapsed(job.get("started_at"), job.get("exited_at")), restoration,
            elapsed(admitted, finished), client_wall,
        )
        summary((i, "first" if i == 1 else "repeat", outcome, health, scope,
                 *("" if value is None else f"{value:.3f}" for value in timings)))

        if wait_code == 124:
            print(f"Client wait timed out. The queue retains the job in {i}-status.stdout.", file=sys.stderr)
            return 124
        if wait_code != 0 or health_code != 0 or health != "healthy" or outcome != "succeeded":
            print(f"Benchmark stopped. Inspect {i}-status.stdout, {i}-wait.stderr and {i}-doctor.stdout.",
                  file=sys.stderr)
            return 1
    return 0


def main(argv):
    args, command = arguments(argv)
    report_dir = Path(tempfile.mkdtemp(prefix="xq-lfs-benchmark-"))
    print(f"Private benchmark files are in {report_dir}", file=sys.stderr)
    with (report_dir / "summary.csv").open("w", newline="") as report:
        writers = (csv.writer(sys.stdout), csv.writer(report))

        def summary(row):
            for writer in writers:
                writer.writerow(row)
            report.flush()
            sys.stdout.flush()

        summary(FIELDS)
        try:
            return benchmark(args, command, report_dir, summary)
        except (OSError, KeyError, ValueError, RuntimeError) as err:
            print(f"Benchmark stopped. {err}", file=sys.stderr)
            return 1
        except KeyboardInterrupt:
            print("Benchmark interrupted. Any admitted job remains in the queue. Check the private files.",
                  file=sys.stderr)
            return 130


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
