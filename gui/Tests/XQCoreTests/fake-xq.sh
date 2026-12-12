#!/bin/sh
# Fake `xq` for GUI tests. Reads canned responses from the directory this
# script sits in and records every invocation in calls.log:
#   cwd:<dir>, one "arg:<value>" line per argument, then "--".
dir=$(cd "$(dirname "$0")" && pwd)
{
  printf 'cwd:%s\n' "$PWD"
  for a in "$@"; do printf 'arg:%s\n' "$a"; done
  echo '--'
} >> "$dir/calls.log"

cmd=$1
shift
sub=$cmd
[ "$cmd" = pause ] && [ "$1" = "--abort" ] && sub=pause-abort
[ "$cmd" = clean ] && [ "$1" = "--apply" ] && sub=clean-apply
[ "$cmd" = install ] && sub="install-$1"
[ "$cmd" = status ] && [ -n "$1" ] && [ "$1" != "--json" ] && sub=status-job

if [ -f "$dir/fail-$sub" ]; then
  cat "$dir/fail-$sub" >&2
  exit 1
fi

case "$sub" in
  status) cat "$dir/status.json" ;;
  status-job) cat "$dir/job.json" ;;
  logs) cat "$dir/logs.txt" ;;
  clean) cat "$dir/clean-preview.json" ;;
  clean-apply) cat "$dir/clean-applied.json" ;;
  init)
    if [ -f "$dir/after-init.json" ]; then
      cp "$dir/after-init.json" "$dir/status.json"
      rm -f "$dir/fail-status"
    fi
    cat "$dir/init.out" 2>/dev/null || echo "Registered dedicated builder"
    ;;
  install-*)
    # Canned stdout/stderr/exit code per install target (install-<target>.out/.err/.code).
    [ -f "$dir/$sub.out" ] && cat "$dir/$sub.out"
    [ -f "$dir/$sub.err" ] && cat "$dir/$sub.err" >&2
    [ -f "$dir/$sub.code" ] && exit "$(cat "$dir/$sub.code")"
    exit 0
    ;;
  cancel|pause|pause-abort|resume)
    # A scenario can stage the state the queue reaches after a control.
    if [ -f "$dir/after-$sub.json" ]; then cp "$dir/after-$sub.json" "$dir/status.json"; fi
    ;;
  *) echo "unknown command: $cmd" >&2; exit 2 ;;
esac
