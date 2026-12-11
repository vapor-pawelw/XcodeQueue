#!/bin/sh
# Live smoke for the XQ-16 cancel path. Runs the real xq binary and the built
# GUI against a temporary repository and HOME, drives the GUI through the macOS
# Accessibility API (like a user), and checks that:
#   - Keep Running sends no `xq cancel`,
#   - the log opens at its latest lines and keeps scrollback,
#   - Copy puts the job's reference on a private test pasteboard (the user's
#     clipboard is never read or written),
#   - Cancel Job + confirm runs `xq cancel JOB` and the job ends `cancelled`.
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
  (cd "$here" && scripts/build-app.sh debug >/dev/null)
  gui_bin=$here/build/XcodeQueue.app/Contents/MacOS/XQueueGUI
fi

# The GUI is pointed at a wrapper that records each invocation, then runs the
# real binary, so "xq cancel ran" is observed rather than inferred.
cat > "$work/xq-wrapper" <<WRAP
#!/bin/sh
echo "\$*" >> "$work/xq-calls.log"
exec "$xq_bin" "\$@"
WRAP
chmod +x "$work/xq-wrapper"

export HOME=$work/home
export XQ_TEST_IDLE_TIMEOUT=1s XQ_TEST_POLL_INTERVAL=100ms
cd "$work/repo"
git init -q .
git -c user.name=smoke -c user.email=smoke@example.invalid commit -q --allow-empty -m init
echo content > file
git add file
git -c user.name=smoke -c user.email=smoke@example.invalid commit -q -m file
"$xq_bin" init >/dev/null
job=$("$xq_bin" run -- sh -c 'i=0; while :; do echo "line $i"; i=$((i+1)); sleep 0.05; done')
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

XQ_TEST_PASTEBOARD=$board XQ_CLI_PATH=$work/xq-wrapper XQ_REPOSITORY=$work/repo "$gui_bin" >"$work/gui.log" 2>&1 &
gui_pid=$!

# AppleScript helper. Buttons are matched by their accessibility description.
ax() { osascript -e "$1" 2>&1; }
# Match our process by PID so a user's already open window is untouched.
app_process="(first application process whose unix id is $gui_pid)"
DETAIL="group 2 of splitter group 1 of group 1 of window 1 of $app_process"

n=0
until [ "$(ax "tell application \"System Events\" to count of windows of $app_process")" = 1 ]; do
  n=$((n+1)); [ $n -gt 40 ] && fail "GUI window did not appear (see $work/gui.log)"; sleep 0.5
done
ax "tell application \"System Events\" to set frontmost of $app_process to true" >/dev/null

# Select the running job: sidebar row 2 (row 1 is the Running heading).
out=$(ax "tell application \"System Events\" to select row 2 of outline 1 of scroll area 1 of group 1 of splitter group 1 of group 1 of window 1 of $app_process") \
  || true
case $out in *"not allowed"*|*"not authorized"*|*assistive*|*-25211*|*-1719*) fail "Accessibility access is required: $out";; esac
n=0
# The detail header holds two buttons: Cancel Job (button 1), then Copy job-N.
until [ "$(ax "tell application \"System Events\" to count of buttons of $DETAIL")" = 2 ]; do
  n=$((n+1)); [ $n -gt 20 ] && fail "job detail did not appear: $out"; sleep 0.5
done

# Copy puts the job's reference on the private test pasteboard, resolvable by xq.
ax "tell application \"System Events\" to click button 2 of $DETAIL" >/dev/null
sleep 1
copied=$(board_text)
[ "$copied" = "$job" ] || fail "Copy put '$copied' on the test pasteboard instead of $job"
"$xq_bin" status "$copied" --json | grep -q "\"id\":\"$job\"" || fail "copied reference does not resolve"
echo "ok: copied $job resolves through xq (private pasteboard, user clipboard untouched)"

# Log follows the newest lines on open (scroll bar value 1.0 means bottom).
at_bottom() {
  ax "tell application \"System Events\" to return (value of scroll bar 1 of scroll area 1 of $DETAIL) > 0.98"
}
sleep 3
[ "$(at_bottom)" = true ] || fail "log did not open at its latest lines"
echo "ok: log opens scrolled to the latest lines"

click_sheet() { # $1 = button description in the confirmation dialog
  ax "tell application \"System Events\"
    set s to sheet 1 of window 1 of $app_process
    repeat with b in (buttons of s)
      if (description of b) is \"$1\" then
        click b
        exit repeat
      end if
    end repeat
  end tell"
}
open_dialog() {
  ax "tell application \"System Events\" to click button 1 of $DETAIL" >/dev/null
  n=0
  until [ "$(ax "tell application \"System Events\" to count of sheets of window 1 of $app_process")" = 1 ]; do
    n=$((n+1)); [ $n -gt 20 ] && fail "confirmation dialog did not appear"; sleep 0.25
  done
}

# 1. Cancel Job, then Keep Running: nothing may be sent.
open_dialog
click_sheet "Keep Running" >/dev/null
sleep 3
grep -q '^cancel' "$work/xq-calls.log" && fail "xq cancel ran after Keep Running"
echo "ok: Keep Running sends no cancel"

# 2. Intentional scrollback survives refreshes (log polls every 2 s).
ax "tell application \"System Events\" to set value of scroll bar 1 of scroll area 1 of $DETAIL to 0.2" >/dev/null
sleep 5
[ "$(at_bottom)" = false ] || fail "scrollback was reset to the bottom by a refresh"
echo "ok: scrolling up is preserved while output grows"

# 3. Cancel Job and confirm.
open_dialog
click_sheet "Cancel Job" >/dev/null
n=0
until grep -q "^cancel $job\$" "$work/xq-calls.log" 2>/dev/null; do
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
