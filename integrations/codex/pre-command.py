"""Adapt a local Codex PreToolUse event to xq hook classify."""

import json
import os
import subprocess
import sys


def handle(event):
    if not isinstance(event, dict):
        raise ValueError("expected a Codex hook event object")
    if event.get("hook_event_name") != "PreToolUse" or event.get("tool_name") != "Bash":
        return {}

    tool_input = event.get("tool_input")
    command = tool_input.get("command") if isinstance(tool_input, dict) else None
    if not isinstance(command, str):
        raise ValueError("expected tool_input.command to be a string")
    # Codex publishes the resolved local tool cwd here, even when the hook
    # itself runs in the session directory.
    cwd = event.get("cwd")
    if not isinstance(cwd, str) or not os.path.isabs(cwd):
        raise ValueError("expected an absolute event cwd")

    result = subprocess.run(
        ["xq", "hook", "classify"],
        input=json.dumps({"schema_version": 1, "command": command, "cwd": cwd}) + "\n",
        text=True,
        encoding="utf-8",
        stdout=subprocess.PIPE,
    )
    if result.returncode:
        raise ValueError(f"xq hook classify exited with status {result.returncode}")

    verdict = json.loads(result.stdout)
    if (
        not isinstance(verdict, dict)
        or type(verdict.get("schema_version")) is not int
        or verdict["schema_version"] != 1
        or verdict.get("decision") not in ("pass", "block")
    ):
        raise ValueError("invalid version 1 classifier verdict")

    response = {}
    if verdict["decision"] == "block":
        message = verdict.get("message")
        if not isinstance(message, str) or not message.strip():
            raise ValueError("classifier block is missing its message")
        response["hookSpecificOutput"] = {
            "hookEventName": "PreToolUse",
            "permissionDecision": "deny",
            "permissionDecisionReason": message,
        }

    diagnostic = verdict.get("diagnostic")
    if diagnostic is not None:
        if not isinstance(diagnostic, dict) or not all(
            isinstance(diagnostic.get(field), str) and diagnostic[field].strip()
            for field in ("code", "message")
        ):
            raise ValueError("invalid classifier diagnostic")
        response["systemMessage"] = diagnostic["message"]
    return response


def main():
    try:
        response = handle(json.load(sys.stdin))
    except FileNotFoundError:
        print("XcodeQueue hook: xq was not found on the hook PATH", file=sys.stderr)
        return 1
    except (OSError, ValueError) as error:
        print(f"XcodeQueue hook: {error}", file=sys.stderr)
        return 1
    if response:
        print(json.dumps(response))
    return 0


if __name__ == "__main__":
    sys.exit(main())
