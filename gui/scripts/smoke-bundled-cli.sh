#!/bin/sh
# Live acceptance for XQ-23: the bundled xq and the streamlined setup.
#
# Builds the app with the real Go xq packaged inside, MOVES it to another folder,
# and launches it with a disposable HOME and a PATH that has no xq. It drives the
# setup sheet through macOS Accessibility like a user would (repository text, client
# toggles, Continue, Set Up) without ever choosing an executable, then checks:
#   - nothing is written before the confirmation,
#   - the Terminal copy, one PATH block in each of .zshenv and .zprofile, the
#     builder and only the chosen account integrations exist
#     afterwards, and the user's own .zprofile lines are kept,
#   - a newly started zsh (login, login interactive, interactive, plain) resolves
#     the same xq and it runs, even though /etc/zprofile's path_helper and a
#     Homebrew-style .zprofile line put a disposable prefix with an older xq first,
#   - repeating setup changes nothing, and a separate local install stays local,
#   - a project-only hook and a duplicate can be moved after review, leaving
#     backups and the other worktree intact,
#   - deleting the Terminal copy leaves the GUI working, and the explicit restore
#     action brings it back,
#   - a stale saved custom path falls back to the bundled xq, and so does a
#     conventional path an earlier version saved by itself,
#   - the installed copy keeps working with the app deleted.
#
# The app uses a throwaway bundle identifier, so its preferences never touch the real
# ones, and everything else lives under a temporary directory. The real HOME, PATH
# and shell files are not read or written.
#
# Needs: macOS, Go, Git, Xcode toolchain, and Accessibility permission for the
# terminal running this script (System Settings > Privacy & Security). The
# Accessibility calls go through scripts/ax-helper.swift, compiled for the run.
# Usage: scripts/smoke-bundled-cli.sh      KEEP=1 keeps the temporary directory.
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/xq-bundled-smoke.XXXXXX")
home="$work/disposable home"
bundle_id="dev.xcodequeue.gui.smoke.$$"
mkdir -p "$home"
echo "work dir: $work"

fail() { echo "FAIL: $*" >&2; exit 1; }
gui_pid=""
stop_gui() {
  if [ -n "$gui_pid" ]; then
    kill "$gui_pid" 2>/dev/null || true
    wait "$gui_pid" 2>/dev/null || true
    gui_pid=""
  fi
}
# The real home folder must come out exactly as it went in.
real_state() {
  { ls -d "$HOME/.local/bin/xq" "$HOME/.local/share/xcodequeue" "$HOME/.local/state/xcodequeue" 2>&1
    stat -f '%m %z %N' "$HOME/.zshenv" "$HOME/.zprofile" "$HOME/.zshrc" "$HOME/.zlogin" \
      "$HOME/.bash_profile" "$HOME/.bash_login" "$HOME/.profile" "$HOME/.bashrc" 2>&1; } | shasum
}
real_before=$(real_state)
cleanup() {
  stop_gui
  [ "$(real_state)" = "$real_before" ] || echo "WARNING: the real home folder changed during this run" >&2
  defaults delete "$bundle_id" >/dev/null 2>&1 || true
  rm -f "$HOME/Library/Preferences/$bundle_id.plist"
  [ -n "${KEEP:-}" ] || rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# --- build, then move the app before anything runs ---------------------------------
(cd "$here" && BUNDLE_ID="$bundle_id" scripts/build-app.sh debug >/dev/null)
mkdir -p "$work/Moved Apps"
app="$work/Moved Apps/Queue Moved.app"
mv "$here/build/XcodeQueue.app" "$app"
codesign --verify --deep --strict "$app" || fail "moved app does not verify"
helper="$app/Contents/Helpers/xq"
[ -x "$helper" ] || fail "no packaged xq at $helper"
echo "ok: app moved to '$app' and its signature verifies"

# --- fixtures ------------------------------------------------------------------------
fixture="$work/fixture"
main="$fixture/main repo"
task="$fixture/task worktree"
mkdir -p "$main"
fixture_git() { env -i HOME="$home" PATH=/usr/bin:/bin GIT_CONFIG_NOSYSTEM=1 git "$@"; }
fixture_git -C "$main" init -q -b main
fixture_git -C "$main" -c user.name=smoke -c user.email=smoke@example.invalid commit -q --allow-empty -m init
fixture_git -C "$main" worktree add -q -b task "$task"

cleanenv() { env -i HOME="$home" PATH=/usr/bin:/bin:/usr/sbin:/sbin TERM=dumb "$@"; }
[ -z "$(cleanenv /bin/zsh -l -c 'command -v xq' || true)" ] || fail "xq is already on the clean PATH"
echo "ok: no xq on PATH in a new login shell before setup"

# Like `brew shellenv` in .zprofile: a prefix holding an older xq goes first.
stale_prefix="$work/stale prefix/bin"
mkdir -p "$stale_prefix"
printf '#!/bin/sh\necho stale-xq\n' >"$stale_prefix/xq"
chmod 755 "$stale_prefix/xq"
user_zprofile="export PATH=\"$stale_prefix:\$PATH\""
printf '%s\n' "$user_zprofile" >"$home/.zprofile"
[ "$(cleanenv /bin/zsh -l -c xq)" = stale-xq ] || fail "the stale prefix is not first before setup"
echo "ok: before setup, a new login shell runs an older xq from a disposable prefix"

launch_gui() {
  # `env` execs the app, so $! is the app's own PID (needed to find its windows).
  env -i HOME="$home" PATH=/usr/bin:/bin:/usr/sbin:/sbin TERM=dumb \
    "$app/Contents/MacOS/XQueueGUI" >>"$work/gui.log" 2>&1 &
  gui_pid=$!
}

# --- Accessibility helpers (find controls by identifier) ----------------------------
ax_tool="$work/ax-helper"
(cd "$here" && swiftc -O scripts/ax-helper.swift -o "$ax_tool") || fail "could not build the Accessibility helper"
ax() { # $1 identifier  $2 action: click | exists | enabled | value | set:TEXT | menu:ITEM
  "$ax_tool" "$gui_pid" "$1" "$2" 2>/dev/null || echo error
}
wait_for() { # $1 description  $2 identifier  $3 action  $4 expected  [$5 tries]
  n=0
  until [ "$(ax "$2" "$3")" = "$4" ]; do
    n=$((n+1)); [ "$n" -gt "${5:-60}" ] && fail "timed out waiting for $1 (last: $(ax "$2" "$3"))"
    sleep 0.5
  done
}
set_toggle() { # $1 identifier  $2 wanted value 0|1
  wait_for "toggle $1 to be usable" "$1" enabled true 40
  [ "$(ax "$1" value)" = "$2" ] || ax "$1" click >/dev/null
  wait_for "toggle $1 = $2" "$1" value "$2" 30
}
gui_reads_bundled_queue() {
  # A visible, current queue with its CLI source is more stable than sampling
  # the short-lived `xq status` process.
  wait_for "$1" queue-using-bundled-xq exists yes 60
}
hash_tree() { (cd "$1" && find . -type f -not -path './.git/*' -print0 | sort -z | xargs -0 shasum | shasum); }

# =====================================================================================
launch_gui
wait_for "the setup sheet" setup-repository exists yes 80
echo "ok: first launch shows setup (no executable was ever chosen)"

# The Terminal row is an optional step: on, with what happens next, nothing written yet.
[ "$(ax setup-terminal value)" = 1 ] || fail "the Terminal option is not on by default for a first install"
ax setup-terminal click >/dev/null
wait_for "the Terminal option to turn off" setup-terminal value 0 20
ax setup-terminal click >/dev/null
wait_for "the Terminal option to turn on" setup-terminal value 1 20
echo "ok: the Terminal option can be skipped and chosen again"

# Skipping leaves one clear action in the middle of the window, and no diagnostic.
ax setup-close click >/dev/null
wait_for "the empty state's Set Up action" empty-setup exists yes 40
[ ! -e "$home/.zshenv" ] && [ ! -e "$home/.local/bin/xq" ] || fail "skipping setup wrote something"
echo "ok: skipping first-run setup leaves the empty state with its Set Up action"
ax empty-setup click >/dev/null
wait_for "setup to reopen from the empty state" setup-repository exists yes 40

ax setup-repository "set:$task" >/dev/null
set_toggle setup-client-claude 1
set_toggle setup-client-codex 0
set_toggle setup-client-opencode 1
set_toggle setup-terminal 1
ax setup-continue click >/dev/null
wait_for "the review page to read the queue" setup-confirm enabled true 80

# Nothing happens before the explicit confirmation.
[ ! -e "$home/.local/bin/xq" ] || fail "xq copied before confirmation"
[ ! -e "$home/.zshenv" ] || fail "startup file written before confirmation"
[ "$(cat "$home/.zprofile")" = "$user_zprofile" ] || fail ".zprofile changed before confirmation"
[ ! -e "$task/.claude" ] && [ ! -e "$task/.opencode" ] || fail "integrations installed before confirmation"
[ ! -e "$home/.claude" ] && [ ! -e "$home/.config/opencode" ] && [ ! -e "$home/.local/share/xcodequeue/agents" ] || fail "account integrations installed before confirmation"
[ ! -d "$home/.local/state/xcodequeue" ] || fail "queue registered before confirmation"
echo "ok: opening, choosing and paging wrote nothing"

ax setup-confirm click >/dev/null
wait_for "setup results" setup-done exists yes 120
# --- results on disk ------------------------------------------------------------------
installed="$home/.local/bin/xq"
[ -x "$installed" ] || fail "Terminal xq was not installed"
cmp -s "$installed" "$helper" || fail "installed xq differs from the packaged one"
for f in .zshenv .zprofile; do
  [ "$(grep -c 'XcodeQueue: put the xq command on PATH' "$home/$f")" = 1 ] || fail "PATH block missing or duplicated in $f"
done
[ "$(head -n 1 "$home/.zprofile")" = "$user_zprofile" ] || fail "the user's .zprofile line was not kept first"
[ -e "$home/.claude/skills/xcodequeue/SKILL.md" ] || fail "Claude account skill missing"
[ -e "$home/.config/opencode/plugins/xcodequeue.js" ] || fail "OpenCode account plugin missing"
[ ! -e "$home/.codex" ] && [ ! -e "$home/.agents" ] || fail "unselected Codex was installed"
[ ! -e "$task/.claude" ] && [ ! -e "$task/.opencode" ] && [ ! -e "$task/.codex" ] || fail "task worktree was touched"
[ ! -e "$main/.claude" ] && [ ! -e "$main/.opencode" ] && [ ! -e "$main/.codex" ] || fail "main worktree was touched"
agent_xq="$home/.local/share/xcodequeue/agents/xq"
cmp -s "$agent_xq" "$helper" || fail "agent helper differs from the packaged one"
for dir in "$main" "$task"; do
  [ "$(cleanenv "$agent_xq" -C "$dir" route)" = queue ] || fail "agent missed the registered queue"
done
[ "$(cleanenv "$agent_xq" -C "$fixture" route)" = direct ] || fail "agent routed an unrelated folder"
echo "ok: selected account integrations cover both worktrees without adding project files"

# A new supported shell resolves the same xq.
for flags in "-l" "-l -i" "-i" ""; do
  found=$(cleanenv /bin/zsh $flags -c 'command -v xq')
  [ "$found" = "$installed" ] || fail "zsh $flags resolved '$found'"
done
shell_status=$(cd "$task" && cleanenv /bin/zsh -l -c 'xq status --json')
echo "$shell_status" | grep -q '"schema_version"' || fail "xq status from a new shell: $shell_status"
login_path=$(cleanenv /bin/zsh -l -c 'print -r -- $PATH')
case "$login_path" in "$home/.local/bin:"*) ;; *) fail "~/.local/bin is not first after path_helper: $login_path" ;; esac
echo "ok: a newly started zsh (login, login interactive, interactive, plain) resolves the installed xq ahead of the older one, and it runs"

ax setup-done click >/dev/null
wait_for "the sheet to close" setup-repository exists notfound 40
gui_reads_bundled_queue "queue status from the packaged xq"
sleep 2
[ "$(ax terminal-restore exists)" = notfound ] || fail "restore banner shown for a healthy setup"
echo "ok: the GUI refreshed the new queue through the packaged xq"

# --- repeating setup changes nothing ------------------------------------------------------
before_env=$(shasum "$home/.zshenv" "$home/.zprofile")
before_tree=$(hash_tree "$task")
before_stat=$(stat -f '%i %m' "$installed")
before_agents=$(shasum "$home/.claude/settings.json" "$home/.config/opencode/plugins/xcodequeue.js" "$agent_xq")
ax more-menu "menu:Set Up Queue and Agents…" >/dev/null
wait_for "setup to reopen" setup-repository exists yes 40
# Foundation may display /private/tmp as /tmp or normalize a trailing slash
# in TMPDIR. Compare the worktrees themselves, including the directory inode.
reopened=$(ax setup-repository value)
[ "$reopened" -ef "$task" ] || fail "reopened setup showed '$reopened', expected the worktree at '$task'"
wait_for "Claude already installed" setup-installed-claude exists yes 40
wait_for "OpenCode already installed" setup-installed-opencode exists yes 40
set_toggle setup-client-codex 0
ax setup-continue click >/dev/null
wait_for "no changes needed" setup-done exists yes 80
[ "$(ax setup-confirm exists)" = notfound ] || fail "setup prompted to reinstall current account integrations"
[ "$(shasum "$home/.zshenv" "$home/.zprofile")" = "$before_env" ] || fail "repeating setup edited a startup file again"
[ "$(hash_tree "$task")" = "$before_tree" ] || fail "repeating setup changed the worktree"
[ "$(stat -f '%i %m' "$installed")" = "$before_stat" ] || fail "repeating setup replaced the installed xq"
[ "$(shasum "$home/.claude/settings.json" "$home/.config/opencode/plugins/xcodequeue.js" "$agent_xq")" = "$before_agents" ] || fail "repeating setup changed an account integration"
echo "ok: repeating setup changed nothing"
ax setup-done click >/dev/null
wait_for "the sheet to close" setup-repository exists notfound 40

# Install a different client only in the selected linked checkout.
ax more-menu "menu:Set Up Queue and Agents…" >/dev/null
wait_for "agent scope" setup-scope-worktree exists yes 40
ax setup-scope-worktree click >/dev/null
set_toggle setup-client-claude 0
set_toggle setup-client-codex 1
set_toggle setup-client-opencode 0
ax setup-continue click >/dev/null
wait_for "worktree-only review" setup-confirm enabled true 80
ax setup-confirm click >/dev/null
wait_for "worktree-only results" setup-done exists yes 120
[ -f "$task/.codex/hooks.json" ] && [ -f "$task/.agents/skills/xcodequeue/SKILL.md" ] || fail "worktree installation missing"
[ ! -e "$home/.codex" ] && [ ! -e "$home/.agents" ] && [ ! -e "$main/.codex" ] || fail "worktree installation escaped its scope"
ax setup-done click >/dev/null
wait_for "the sheet to close" setup-repository exists notfound 40
echo "ok: explicit worktree setup is limited to the chosen checkout"

# --- review and move both a project-only install and a duplicate ------------------------
stop_gui
cleanenv "$helper" -C "$task" install opencode >"$work/project-install"
before_move=$(hash_tree "$task")
rm -f "$installed"
launch_gui
wait_for "Terminal copy missing" terminal-restore exists yes 60
wait_for "worktree integration notice" review-worktree-agents enabled true 60
ax dismiss-worktree-agents click >/dev/null
wait_for "dismissed worktree notice" review-worktree-agents exists notfound 40
[ "$(hash_tree "$task")" = "$before_move" ] && [ ! -e "$home/.codex" ] || fail "dismissal changed an integration"
stop_gui
launch_gui
wait_for "worktree integration notice on next launch" review-worktree-agents enabled true 60
ax review-worktree-agents click >/dev/null
wait_for "Codex migration choice" setup-migrate-codex enabled true 60
wait_for "duplicate OpenCode choice" setup-migrate-opencode enabled true 60
[ "$(ax setup-migrate-codex value)" = 0 ] && [ "$(ax setup-migrate-opencode value)" = 0 ] || fail "migration was preselected"
set_toggle setup-migrate-codex 1
set_toggle setup-migrate-opencode 1
ax setup-continue click >/dev/null
wait_for "migration review" setup-confirm enabled true 60
[ "$(hash_tree "$task")" = "$before_move" ] && [ ! -e "$home/.codex" ] || fail "migration changed files during review"
ax setup-confirm click >/dev/null
wait_for "migration results" setup-done exists yes 120
wait_for "Codex backup" setup-backup-codex exists yes 40
wait_for "OpenCode backup" setup-backup-opencode exists yes 40
[ -f "$home/.codex/hooks.json" ] && [ ! -e "$task/.codex/hooks/xcodequeue-pre-command.py" ] || fail "Codex migration failed"
[ ! -e "$task/.opencode/plugins/xcodequeue.js" ] && [ -f "$home/.config/opencode/plugins/xcodequeue.js" ] || fail "OpenCode migration failed"
[ ! -e "$main/.opencode" ] && [ ! -e "$main/.codex" ] || fail "migration affected another worktree"
[ ! -e "$installed" ] || fail "moving an agent integration also installed the Terminal command"
cmp -s "$agent_xq" "$helper" || fail "account helper changed while moving the integration"
ax setup-done click >/dev/null
wait_for "migration sheet to close" setup-repository exists notfound 40
echo "ok: reviewed account migration retired both project hooks and showed backups"

# --- without a Terminal copy the GUI keeps working, restore is explicit ----------------
sleep 3
gui_reads_bundled_queue "queue status after deleting the Terminal copy"
kill -0 "$gui_pid" 2>/dev/null || fail "GUI exited"
[ ! -e "$installed" ] || fail "something recreated the Terminal copy on its own"
stop_gui
launch_gui
wait_for "the restore banner" terminal-restore exists yes 80
gui_reads_bundled_queue "queue status after reopening without the Terminal copy"
[ ! -e "$installed" ] || fail "opening the app recreated the Terminal copy"
echo "ok: GUI works without the Terminal copy, which stays gone until asked"
before_env=$(shasum "$home/.zshenv" "$home/.zprofile")
ax terminal-restore click >/dev/null
n=0; until [ -x "$installed" ]; do n=$((n+1)); [ $n -gt 40 ] && fail "restore did not recreate xq"; sleep 0.5; done
cmp -s "$installed" "$helper" || fail "restored xq differs"
[ "$(shasum "$home/.zshenv" "$home/.zprofile")" = "$before_env" ] || fail "restore duplicated the PATH edit"
[ "$(cleanenv /bin/zsh -l -c 'command -v xq')" = "$installed" ] || fail "restored xq is not on PATH"
wait_for "the banner to clear" terminal-restore exists notfound 40
echo "ok: the explicit restore action brought the Terminal copy back"

# --- a stale saved custom path falls back to the bundled xq -------------------------------
stop_gui
defaults write "$bundle_id" xq.cliPath "$work/gone/xq"
launch_gui
gui_reads_bundled_queue "fallback from a missing saved path"
echo "ok: a saved xq path that no longer exists falls back to the bundled xq"
stop_gui
# Versions before the bundled copy saved whichever conventional xq they found.
defaults write "$bundle_id" xq.cliPath "$installed"
defaults delete "$bundle_id" xq.cliPathChosen >/dev/null 2>&1 || true
launch_gui
gui_reads_bundled_queue "fallback from the previously auto-selected xq"
echo "ok: a conventional path saved by an earlier version gives way to the bundled xq"
stop_gui

# --- the installed copy is independent of the app -----------------------------------------
rm -rf "$app"
[ "$(cleanenv /bin/zsh -l -c 'command -v xq')" = "$installed" ] || fail "xq vanished with the app"
(cd "$task" && cleanenv /bin/zsh -l -c 'xq status --json' | grep -q '"schema_version"') || fail "installed xq needs the app"
[ "$(cleanenv "$agent_xq" -C "$task" route)" = queue ] || fail "account helper needs the app"
echo "ok: the installed xq works with the app deleted"
[ "$(real_state)" = "$real_before" ] || fail "the real home folder (PATH files, ~/.local) changed"
echo "ok: the real home folder, PATH files and preferences were not touched"
echo "SMOKE PASSED ($work)"
