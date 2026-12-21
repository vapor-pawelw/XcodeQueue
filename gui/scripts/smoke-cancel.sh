#!/bin/sh
# Live smoke for the XQ-16 cancel path. Runs the real xq binary and the built
# GUI against a temporary repository and HOME, drives the GUI through the macOS
# Accessibility API (like a user), and checks that:
#   - Pause and Resume target this queue and leave the active job alone,
#   - Keep Running sends no `xq cancel`,
#   - the active job opens at the latest output, keeps scrollback and can jump to the latest lines,
#   - Copy puts the job's reference on a private test pasteboard (the user's
#     clipboard is never read or written),
#   - Confirming cancellation targets this admission, and the job ends `cancelled`.
#
# Needs: macOS, Go, Git, Xcode toolchain, and Accessibility permission for the
# terminal that runs this script (System Settings > Privacy & Security).
# Usage: scripts/smoke-cancel.sh        (builds xq and the app if not given)
#   XQ_BIN=/path/to/xq    use an existing binary
#   GUI_BIN=/path/to/XQueueGUI   use an existing GUI executable
# The GUI is launched with XQ_TEST_PASTEBOARD set to a unique pasteboard name,
# so Copy writes there and NSPasteboard.general is left alone.
# The temporary directory is left in place and printed for inspection.
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
root=$(cd "$here/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/xq-gui-smoke.XXXXXX")
mkdir "$work/home" "$work/repo"
echo "work dir: $work"

fail() { echo "FAIL: $*" >&2; exit 1; }
gui_pid=""
job=""
board="xq-gui-smoke.$$.$(date +%s)"
# Read or release the private pasteboard (JavaScript for Automation, no clipboard use).
board_text() {
  osascript -l JavaScript -e 'ObjC.import("AppKit");
    function run(argv) {
      var s = $.NSPasteboard.pasteboardWithName(argv[0]).stringForType($.NSPasteboardTypeString);
      return s ? ObjC.unwrap(s) : "";
    }' "$board" 2>/dev/null || true
}
cleanup() {
  osascript -l JavaScript -e 'ObjC.import("AppKit"); function run(argv) { $.NSPasteboard.pasteboardWithName(argv[0]).releaseGlobally; }' "$board" >/dev/null 2>&1 || true
  if [ -n "$gui_pid" ]; then
    kill "$gui_pid" 2>/dev/null || true
    wait "$gui_pid" 2>/dev/null || true
  fi
  if [ -n "$job" ]; then
    "$xq_bin" cancel "$job" >/dev/null 2>&1 || true
    "$xq_bin" wait "$job" --timeout 5s >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

xq_bin=${XQ_BIN:-}
if [ -z "$xq_bin" ]; then
  xq_bin=$work/xq
  (cd "$root" && go build -o "$xq_bin" ./cmd/xq)
fi
gui_bin=${GUI_BIN:-}
if [ -z "$gui_bin" ]; then
  (cd "$here" && BUNDLE_ID="dev.xcodequeue.gui.cancel.$$" scripts/build-app.sh debug >/dev/null)
  gui_bin=$here/build/XcodeQueue.app/Contents/MacOS/XQueueGUI
fi
ax_tool="$work/ax-helper"
swiftc -O "$here/scripts/ax-helper.swift" -o "$ax_tool"

# The GUI is pointed at a wrapper that records each invocation, then runs the
# real binary, so "xq cancel ran" is observed rather than inferred.
cat > "$work/xq-wrapper" <<WRAP
#!/bin/sh
echo "\$*" >> "$work/xq-calls.log"
exec "$xq_bin" "\$@"
WRAP
chmod +x "$work/xq-wrapper"

export HOME=$work/home CFFIXED_USER_HOME=$work/home
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export XQ_TEST_IDLE_TIMEOUT=1s XQ_TEST_POLL_INTERVAL=100ms
cd "$work/repo"
git init -q .
git -c user.name=smoke -c user.email=smoke@example.invalid commit -q --allow-empty -m init
echo content > file
git add file
git -c user.name=smoke -c user.email=smoke@example.invalid commit -q -m file
"$xq_bin" init >/dev/null
# Start with a full tail so the scroll test does not depend on window
# height or on the number of shell sleeps completed before the first poll.
job=$("$xq_bin" run -- sh -c '
  i=0
  while [ "$i" -lt 250 ]; do echo "line $i"; i=$((i+1)); done
  while :; do echo "line $i"; i=$((i+1)); sleep 0.05; done
')
echo "job: $job"

status_json() { "$xq_bin" status --json; }
outcome() {
  status_json | python3 -c 'import json,sys
d=json.load(sys.stdin)
j=[j for j in d["jobs"] if j["id"]==sys.argv[1]]
print((j[0].get("outcome") or j[0].get("phase") or "") if j else "")' "$job"
}
n=0
while [ "$(outcome)" != running ]; do
  n=$((n+1)); [ $n -gt 60 ] && fail "job never reached running (got '$(outcome)')"; sleep 0.5
done
expected_cancel="cancel $job"
control_token=$(status_json | python3 -c 'import json,sys
job=next(j for j in json.load(sys.stdin)["jobs"] if j["id"]==sys.argv[1])
print(job.get("control_token", ""))' "$job")
if [ -n "$control_token" ]; then
  expected_cancel="$expected_cancel --if-job $control_token"
fi

XQ_TEST_PASTEBOARD=$board XQ_CLI_PATH=$work/xq-wrapper XQ_REPOSITORY=$work/repo "$gui_bin" >"$work/gui.log" 2>&1 &
gui_pid=$!

# Use identifiers so the test is independent of the detail and sheet layout.
ax() { osascript -e "$1" 2>&1; }
control() { "$ax_tool" "$gui_pid" "$1" "$2"; }
app_process="(first application process whose unix id is $gui_pid)"

n=0
until [ "$(ax "tell application \"System Events\" to count of windows of $app_process")" = 1 ]; do
  n=$((n+1)); [ $n -gt 40 ] && fail "GUI window did not appear (see $work/gui.log)"; sleep 0.5
done
ax "tell application \"System Events\" to set frontmost of $app_process to true" >/dev/null

n=0
until [ "$(control copy-job-reference exists)" = yes ]; do
  n=$((n+1)); [ $n -gt 20 ] && fail "active job detail did not open"; sleep 0.5
done
echo "ok: the active job opened on launch"

# Copy puts the job's reference on the private test pasteboard, resolvable by xq.
[ "$(control copy-job-reference click)" = ok ] || fail "could not copy the job reference"
sleep 1
copied=$(board_text)
[ "$copied" = "$job" ] || fail "Copy put '$copied' on the test pasteboard instead of $job"
"$xq_bin" status "$copied" --json | grep -q "\"id\":\"$job\"" || fail "copied reference does not resolve"
echo "ok: copied $job resolves through xq (private pasteboard, user clipboard untouched)"

# Opening a report is read-only. Only the explicit copy replaces the reference.
[ "$(control more-menu 'menu:Diagnostic Report…')" = ok ] || fail "could not open diagnostics"
n=0
until [ "$(control copy-diagnostic-report enabled)" = true ]; do
  n=$((n+1)); [ $n -le 60 ] || fail "diagnostic report did not load"; sleep 0.25
done
[ "$(board_text)" = "$job" ] || fail "opening diagnostics changed the test pasteboard"
[ "$(control copy-diagnostic-report click)" = ok ] || fail "could not copy the report"
board_text | python3 -c 'import json,sys
text=sys.stdin.read()
report=json.loads(text)
assert report["product"] == "XcodeQueue" and report["report_version"] == 1
assert report["window"]["selected"]["job"] == sys.argv[1]
assert report["queue"]["active_job_id"] == sys.argv[1]
assert report["processes"] == []
assert not any(item in text for item in (sys.argv[2], "argv", "token", "line 240"))' "$job" "$work" ||
  fail "unexpected clipboard report"
[ "$(control close-diagnostic-report click)" = ok ] || fail "could not close the report"
echo "ok: preview left the board untouched and Copy Report included the running job"

# Wait for the first scrollable sample and the initial AppKit layout.
at_bottom() {
  control job-output vscroll | awk '$0 ~ /^[0-9.]+$/ && $0 > 0.98 { bottom = 1 } END { exit !bottom }'
}
wait_for_bottom() {
  attempts=0
  until at_bottom; do
    attempts=$((attempts+1))
    [ "$attempts" -le 40 ] || fail "$1 (scroll position: $(control job-output vscroll))"
    sleep 0.25
  done
}
wait_for_bottom "log did not open at its latest lines"
echo "ok: log opens scrolled to the latest lines"

# The toolbar must use the registration shown when the button was clicked.
# Older CLIs lack queue_token and accept only the unguarded spelling.
queue_token=$(status_json | python3 -c 'import json,sys; print(json.load(sys.stdin).get("queue_token", ""))')
check_dispatch() {
  expected="$1"
  if [ -n "$queue_token" ]; then expected="$expected --if-queue $queue_token"; fi
  [ "$(control "queue-$1" click)" = ok ] || fail "could not click $1"
  attempts=0
  until [ "$(control "queue-$2" enabled)" = true ]; do
    attempts=$((attempts+1))
    [ "$attempts" -le 40 ] || fail "$2 never became available after $1"
    sleep 0.25
  done
  [ "$(grep -E "^$1( |$)" "$work/xq-calls.log")" = "$expected" ] || fail "unexpected $1 invocation"
  status_json | python3 -c 'import json,sys
status=json.load(sys.stdin)
assert status["paused"] == (sys.argv[1] == "pause")
assert status.get("queue_token", "") == sys.argv[2]
assert status["active_job_id"] == sys.argv[3]
assert any(j["id"] == sys.argv[3] and j.get("phase") == "running" for j in status["jobs"])' "$1" "$queue_token" "$job" || fail "unexpected queue state after $1"
}
check_dispatch pause resume
check_dispatch resume pause
echo "ok: Pause and Resume targeted the displayed queue and kept the active build running"

open_dialog() {
  [ "$(control cancel-job click)" = ok ] || fail "could not open cancellation confirmation"
  n=0
  until [ "$(control confirm-queue-action exists)" = yes ]; do
    n=$((n+1)); [ $n -gt 20 ] && fail "confirmation dialog did not appear"; sleep 0.25
  done
}

# 1. Cancel Job, then Keep Running: nothing may be sent.
open_dialog
[ "$(control keep-running click)" = ok ] || fail "could not dismiss cancellation confirmation"
sleep 3
grep -q '^cancel' "$work/xq-calls.log" && fail "xq cancel ran after Keep Running"
echo "ok: Keep Running sends no cancel"

# 2. Intentional scrollback survives refreshes (log polls every 2 s).
[ "$(control job-output vscroll:0.2)" = ok ] || fail "could not scroll back in the log"
sleep 5
if at_bottom; then fail "scrollback was reset to the bottom by a refresh"; fi
echo "ok: scrolling up is preserved while output grows"
[ "$(control jump-to-latest click)" = ok ] || fail "Jump to Latest did not appear for scrollback"
wait_for_bottom "Jump to Latest did not go to the log's latest lines"
echo "ok: Jump to Latest returns to live output"

# 3. Cancel Job and confirm.
open_dialog
[ "$(control confirm-queue-action click)" = ok ] || fail "could not confirm cancellation"
n=0
until grep -Fqx "$expected_cancel" "$work/xq-calls.log" 2>/dev/null; do
  n=$((n+1)); [ $n -gt 20 ] && fail "confirming Cancel Job never ran 'xq cancel $job'"; sleep 0.5
done
echo "ok: xq cancel $job was invoked"
n=0
until [ "$(outcome)" = cancelled ]; do
  n=$((n+1)); [ $n -gt 60 ] && fail "job did not reach cancelled (got '$(outcome)')"; sleep 0.5
done
echo "ok: job outcome is cancelled"
echo "recorded xq calls:"; grep -v '^status\|^logs' "$work/xq-calls.log" | sed 's/^/  xq /'
echo "SMOKE PASSED ($work)"
