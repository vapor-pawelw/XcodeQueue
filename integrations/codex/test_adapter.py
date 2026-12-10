import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


ADAPTER = Path(__file__).resolve().parent
MANIFEST = json.loads((ADAPTER / "manifest.json").read_text())
HOOK = MANIFEST["config_edits"][0]["value"]["hooks"][0]["command"]
HINT = "Submit the equivalent argv with `xq run -- PROGRAM ARG...`."


class AdapterTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        main = self.root / "main"
        linked = self.root / "linked checkout"

        def git(*args):
            subprocess.run(
                ["git", "-C", str(main), *args], check=True, capture_output=True
            )

        main.mkdir()
        git("init", "--quiet")
        git(
            "-c", "user.name=Hook Fixture", "-c", "user.email=fixture@example.invalid",
            "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "Fixture",
        )
        git("worktree", "add", "--detach", str(linked), "HEAD")
        for checkout in (main, linked):
            (checkout / "subdir").mkdir()
            hook_file = checkout / MANIFEST["files"][0]["destination"]
            hook_file.parent.mkdir(parents=True)
            shutil.copyfile(ADAPTER / "pre-command.py", hook_file)

        bin_path = self.root / "bin"
        bin_path.mkdir()
        xq = bin_path / "xq"
        xq.write_text(
            """#!/usr/bin/env python3
import json
import os
import sys

assert sys.argv[1:] == ["hook", "classify"]
assert json.load(sys.stdin) == json.loads(os.environ["EXPECTED_REQUEST"])
print(os.environ["CLASSIFIER_STDOUT"])
sys.exit(int(os.environ["CLASSIFIER_STATUS"]))
"""
        )
        xq.chmod(0o755)
        (bin_path / "python3").symlink_to(sys.executable)
        self.env = {**os.environ, "PATH": f"{bin_path}{os.pathsep}{os.environ['PATH']}"}

    def invoke(self, command, cwd, verdict, *, session_cwd="main", status=0, **event_fields):
        cwd = str(self.root / cwd)
        request = {"schema_version": 1, "command": command, "cwd": cwd}
        event = {
            "hook_event_name": "PreToolUse",
            "tool_name": "Bash",
            "tool_input": {"command": command},
            "cwd": cwd,
            "session_id": "test-session",
            "turn_id": "test-turn",
            "model": "fixture",
            "permission_mode": "default",
            "transcript_path": None,
            "tool_use_id": "test-call",
            **event_fields,
        }
        return subprocess.run(
            ["/bin/sh", "-c", HOOK],
            cwd=self.root / session_cwd,
            env={
                **self.env,
                "EXPECTED_REQUEST": json.dumps(request),
                "CLASSIFIER_STDOUT": verdict,
                "CLASSIFIER_STATUS": str(status),
            },
            input=json.dumps(event),
            text=True,
            capture_output=True,
            check=False,
        )

    def test_synthetic_events(self):
        for case in json.loads((ADAPTER / "testdata" / "events.json").read_text()):
            with self.subTest(case=case["name"]):
                verdict = {"schema_version": 1, "decision": case["decision"]}
                if case["decision"] == "block":
                    verdict["message"] = HINT
                result = self.invoke(
                    case["command"], case["cwd"], json.dumps(verdict),
                    session_cwd=case.get("session_cwd", "main"),
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stderr, "")
                if case["decision"] == "pass":
                    self.assertEqual(result.stdout, "")
                else:
                    self.assertEqual(json.loads(result.stdout), {
                        "hookSpecificOutput": {
                            "hookEventName": "PreToolUse",
                            "permissionDecision": "deny",
                            "permissionDecisionReason": HINT,
                        },
                    })

    def test_pass_surfaces_diagnostic(self):
        result = self.invoke("sh -c 'xcodebuild'", "main", json.dumps({
            "schema_version": 1,
            "decision": "pass",
            "diagnostic": {
                "code": "unsupported_wrapper",
                "message": "Command inside shell wrapper could not be inspected.",
            },
        }))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {
            "systemMessage": "Command inside shell wrapper could not be inspected.",
        })

    def test_classifier_errors_are_hook_errors(self):
        for verdict, status in (
            ("bad JSON", 0),
            ('{"schema_version":2,"decision":"pass"}', 0),
            ('{"schema_version":1,"decision":"block"}', 0),
            ("", 2),
        ):
            with self.subTest(verdict=verdict, status=status):
                result = self.invoke("xcodebuild", "main", verdict, status=status)
                self.assertEqual(result.returncode, 1)
                self.assertEqual(result.stdout, "")
                self.assertIn("XcodeQueue hook:", result.stderr)

    def test_malformed_shell_event(self):
        result = self.invoke("xcodebuild", "main", "", tool_input={})
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn("tool_input.command", result.stderr)

    def test_ignores_non_shell_event(self):
        result = self.invoke("xcodebuild", "main", "", tool_name="apply_patch")
        self.assertEqual((result.returncode, result.stdout, result.stderr), (0, "", ""))


if __name__ == "__main__":
    unittest.main()
