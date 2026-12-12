#!/usr/bin/env python3
"""Check account discovery with Codex's local app-server and disposable Git checkouts."""

import argparse
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import tempfile


def discover(codex, folders, env):
    """Only request integration metadata. No thread, user message or tool execution."""
    paths = [str(folder) for folder in folders]
    server = subprocess.Popen(
        [codex, "app-server", "--stdio"], cwd=paths[1], env=env,
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
    )

    def rpc(number, method, params):
        request = {"method": method, "params": params}
        if number is not None:
            request["id"] = number
        server.stdin.write(json.dumps(request) + "\n")
        server.stdin.flush()
        if number is not None:
            for line in server.stdout:
                message = json.loads(line)
                if message.get("id") != number:
                    continue
                if "error" in message:
                    raise RuntimeError(f"{method} failed: {message['error']}")
                return message["result"]
            raise RuntimeError(f"Codex closed before replying to {method}")

    def deadline(*_):
        raise TimeoutError("Codex did not finish discovery within 30 seconds")

    previous = signal.signal(signal.SIGALRM, deadline)
    signal.alarm(30)
    try:
        rpc(1, "initialize", {
            "clientInfo": {"name": "xq_discovery", "version": "1"},
            "capabilities": {"experimentalApi": True},
        })
        rpc(None, "initialized", {})
        for number, resource in enumerate(("skills", "hooks"), 2):
            rows = rpc(number, resource + "/list", {"cwds": paths})["data"]
            if len(rows) != len(paths) or {row["cwd"] for row in rows} != set(paths):
                raise RuntimeError(f"Unexpected {resource} folders from Codex")
            for row in rows:
                items = [
                    entry for entry in row[resource]
                    if "xcodequeue" in entry.get("command", entry.get("name", ""))
                ]
                if len(items) != 1 or row.get("errors"):
                    raise RuntimeError(f"{row['cwd']}: expected one {resource} result without errors")
                entry = items[0]
                source = entry.get("sourcePath", entry.get("path", ""))
                if not source.startswith(env["HOME"] + "/") or not entry.get("enabled"):
                    raise RuntimeError(f"Unexpected {resource} source or disabled entry at {source}")
                label = entry.get("trustStatus", "enabled")
                print(f"{Path(row['cwd']).name}: {resource} discovered ({label})")
    finally:
        signal.alarm(0)
        signal.signal(signal.SIGALRM, previous)
        server.stdin.close()
        try:
            server.wait(timeout=3)
        except subprocess.TimeoutExpired:
            server.terminate()
            try:
                server.wait(timeout=3)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--xq", default="xq", help="path to the current xq executable")
    args = parser.parse_args()
    binary, codex = shutil.which(args.xq), shutil.which("codex")
    if not binary or not codex:
        parser.error("put Codex CLI on PATH and pass --xq /path/to/xq")
    xq = str(Path(binary).resolve())
    codex = str(Path(codex).resolve())
    with tempfile.TemporaryDirectory(prefix="xq-discovery-") as directory:
        root = Path(directory).resolve()
        home, main, task, clone = [root / name for name in ("Test Home", "Main", "Task", "Clone")]
        home.mkdir()
        (root / "tmp").mkdir()
        env = {
            "PATH": os.environ["PATH"], "HOME": str(home), "CFFIXED_USER_HOME": str(home),
            "CODEX_HOME": str(home / ".codex"), "XDG_CONFIG_HOME": str(home / ".config"),
            "XDG_CACHE_HOME": str(home / ".cache"), "XDG_DATA_HOME": str(home / ".local/share"),
            "TMPDIR": str(root / "tmp"), "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
            "LANG": "en_US.UTF-8",
        }

        def run(*argv):
            return subprocess.check_output(argv, cwd=root, env=env, text=True, timeout=30).strip()

        run("git", "init", "-q", main)
        run("git", "-C", main, "-c", "user.name=Fixture", "-c", "user.email=xq@example.invalid",
            "commit", "-qm", "initial", "--allow-empty")
        run("git", "clone", "-q", main, clone)
        run(xq, "install", "--global", "codex")
        run(xq, "-C", main, "init")
        run("git", "-C", main, "worktree", "add", "-q", "--detach", task)
        folders = (main, task, clone)
        helper = home / ".local/share/xcodequeue/agents/xq"
        decisions = [run(helper, "-C", folder, "route") for folder in folders]
        if decisions != ["queue", "queue", "direct"]:
            raise RuntimeError(f"Unexpected routes: {decisions}")
        print("Main and Task share a queue. Clone runs directly.")
        print(run(codex, "--version"))
        discover(codex, folders, env)


if __name__ == "__main__":
    main()
