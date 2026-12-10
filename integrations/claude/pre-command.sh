#!/bin/sh
# XcodeQueue Claude Code PreToolUse hook for the Bash tool.
#
# Reads the client's hook event on stdin, asks the shared classifier
# (`xq hook classify`, protocol version 1) about the command and working
# directory, and returns Claude Code's documented PreToolUse response:
#   block -> exit 0 with hookSpecificOutput.permissionDecision "deny"
#   pass  -> exit 0 and no decision, so the normal permission flow applies
# This script never runs, evaluates or rewrites the submitted command.
# An invocation or protocol failure exits 1 with a message on stderr. Claude
# Code treats that as a non-blocking hook error, so a missing xq cannot lock
# every shell command; the failure is shown to the user.
#
# XQ_BIN overrides the xq executable (default: xq from PATH).
# XQ_CLAUDE_JSON_TOOL=jq|plutil forces the JSON helper (default: jq, then plutil).

set -u

fail() {
    echo "xcodequeue hook: $*" >&2
    exit 1
}

work=$(mktemp -d "${TMPDIR:-/tmp}/xq-claude-hook.XXXXXX") || fail "cannot create temporary directory"
trap 'rm -rf "$work"' EXIT HUP INT TERM

xq=${XQ_BIN:-xq}
tool=${XQ_CLAUDE_JSON_TOOL:-}
if [ -z "$tool" ]; then
    if command -v jq >/dev/null 2>&1; then
        tool=jq
    elif command -v plutil >/dev/null 2>&1; then
        tool=plutil
    else
        fail "jq or plutil is required to read the hook event"
    fi
fi
case $tool in
jq | plutil) ;;
*) fail "unsupported XQ_CLAUDE_JSON_TOOL" ;;
esac

cat >"$work/event.json" || fail "cannot read hook event"

# Extract a string field from a JSON file into a path. Fails when the file is
# not a JSON object. A missing or non-string field yields an empty file.
extract() { # file keypath out
    case $tool in
    jq)
        jq -j --arg p "$2" 'if type != "object" then error("not an object") else (getpath($p | split(".")) // "") | if type == "string" then . else "" end end' "$1" >"$3"
        ;;
    plutil)
        # plutil cannot lint JSON, so an event without a tool_name is invalid.
        plutil -type tool_name "$1" >/dev/null 2>&1 || return 1
        if plutil -type "$2" "$1" >/dev/null 2>&1; then
            [ "$(plutil -type "$2" "$1")" = string ] || { : >"$3"; return 0; }
            plutil -extract "$2" raw -o "$3" "$1"
        else
            : >"$3"
        fi
        ;;
    esac
}

extract "$work/event.json" tool_name "$work/tool_name" || fail "hook event is not valid JSON"
[ "$(cat "$work/tool_name")" = Bash ] || exit 0
extract "$work/event.json" tool_input.command "$work/command" || fail "hook event is not valid JSON"
extract "$work/event.json" cwd "$work/cwd" || fail "hook event is not valid JSON"
[ -s "$work/command" ] || exit 0
[ -s "$work/cwd" ] || fail "hook event has no cwd"

# Build the version 1 classifier request.
case $tool in
jq)
    jq -n -c --rawfile command "$work/command" --rawfile cwd "$work/cwd" \
        '{schema_version: 1, command: $command, cwd: $cwd}' >"$work/request.json" || fail "cannot build classifier request"
    ;;
plutil)
    # plutil mistakes an empty object for another format, so seed the file.
    printf '{"schema_version":1}' >"$work/seed.json"
    plutil -insert command -string "$(cat "$work/command")" -o "$work/seed2.json" "$work/seed.json" &&
        plutil -insert cwd -string "$(cat "$work/cwd")" -o "$work/request.json" "$work/seed2.json" || fail "cannot build classifier request"
    ;;
esac

"$xq" hook classify <"$work/request.json" >"$work/verdict.json" 2>"$work/stderr" ||
    fail "xq hook classify failed: $(head -c 2000 "$work/stderr")"

# Read the verdict. Fields are joined by the unit separator.
case $tool in
jq)
    jq -r 'if type == "object" and .schema_version == 1 and (.decision == "block" or .decision == "pass")
        then [.decision, (.message // ""), (.diagnostic.code // ""), (.diagnostic.message // "")] | join("\u001f")
        else error("bad verdict") end' "$work/verdict.json" >"$work/fields" 2>/dev/null || fail "unexpected classifier output"
    ;;
plutil)
    [ "$(plutil -extract schema_version raw -o - "$work/verdict.json" 2>/dev/null)" = 1 ] || fail "unexpected classifier output"
    sep=$(printf '\037')
    field() { plutil -extract "$1" raw -o - "$work/verdict.json" 2>/dev/null || true; }
    d=$(field decision)
    case $d in block | pass) ;; *) fail "unexpected classifier output" ;; esac
    printf '%s%s%s%s%s%s%s\n' "$d" "$sep" "$(field message)" "$sep" "$(field diagnostic.code)" "$sep" "$(field diagnostic.message)" >"$work/fields"
    ;;
esac

sep=$(printf '\037')
IFS=$sep read -r decision message code diag <"$work/fields"

reason=$message
note=
if [ -n "$code" ]; then
    note="XcodeQueue coverage ($code): $diag"
fi

if [ "$decision" = block ]; then
    [ -n "$message" ] || fail "classifier block has no message"
    [ -z "$note" ] || reason="$message
$note"
    case $tool in
    jq)
        jq -n -c --arg r "$reason" '{hookSpecificOutput: {hookEventName: "PreToolUse", permissionDecision: "deny", permissionDecisionReason: $r}}'
        ;;
    plutil)
        printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny"}}' >"$work/out.json"
        plutil -insert hookSpecificOutput.permissionDecisionReason -string "$reason" -o - "$work/out.json"
        ;;
    esac
    exit 0
fi

# A pass with a coverage diagnostic reaches the user without changing the decision.
if [ -n "$note" ]; then
    case $tool in
    jq) jq -n -c --arg m "$note" '{systemMessage: $m}' ;;
    plutil)
        printf '{"systemMessage":""}' >"$work/out.json"
        plutil -replace systemMessage -string "$note" -o - "$work/out.json"
        ;;
    esac
fi
exit 0
