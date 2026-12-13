#!/bin/bash
# Run non-interactive checks on macOS, including Swift tests with real CLIs.
set -euo pipefail
cd "$(dirname "$0")/.."

go_args=(-count=1 -timeout 15m)
swift_only=false
usage() { echo "Usage: $0 [--race | --swift-only]"; }
if (( $# > 1 )); then usage >&2; exit 2; fi
case "${1:-}" in
    --race) go_args+=(-race); export XQ_E2E_RACE=1 ;;
    --swift-only) swift_only=true ;;
    --help|-h) usage; exit 0 ;;
    "") ;;
    *) usage >&2; exit 2 ;;
esac

tools=(git go)
if [[ $swift_only == false ]]; then tools+=(python3 node); fi
for tool in "${tools[@]}"; do
    if ! command -v "$tool" >/dev/null; then
        echo "Install $tool to run all checks." >&2
        exit 1
    fi
done
if ! xcrun --find xcodebuild >/dev/null 2>&1 || ! xcodebuild -version >/dev/null 2>&1; then
    echo "Select full Xcode with DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer and retry." >&2
    exit 1
fi

scratch=$(mktemp -d "${TMPDIR:-/tmp}/xq-check.XXXXXXXX")
scratch=$(cd "$scratch" && pwd -P)
trap 'rm -rf -- "$scratch"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
unset XQ_BIN XQ_OLD_BIN XQ_PRE_GUARD_BIN XQ_TEST_XCODE XQ_JOB_ID
unset XQ_TEST_BARRIER_DIR XQ_TEST_POLL_INTERVAL XQ_TEST_CANCEL_POLL_INTERVAL
unset XQ_TEST_RECHECK_INTERVAL XQ_TEST_IDLE_TIMEOUT

if [[ $swift_only == false ]]; then
    echo "Checking Go packages and running the CLI against disposable repositories"
    go vet ./...
    go test "${go_args[@]}" ./...
    echo "Checking the Codex adapter (Claude and OpenCode run in the Go suite)"
    python3 -B integrations/codex/test_adapter.py
fi

echo "Building the current xq for the macOS tests"
echo "macOS $(sw_vers -productVersion)"
xcodebuild -version
swift --version
go version
git --version
go build -trimpath -o "$scratch/xq" ./cmd/xq
export XQ_BIN="$scratch/xq"
build_previous_cli() {
    local revision=$1 name=$2
    if ! git cat-file -e "$revision^{commit}" 2>/dev/null; then
        echo "Skipped $name CLI checks. Use a full clone to include them." >&2
        return 0
    fi
    echo "Building the $name CLI to check compatibility"
    mkdir "$scratch/$name"
    git archive "$revision" | tar -xf - -C "$scratch/$name"
    (cd "$scratch/$name" && go build -trimpath -o "$scratch/xq-$name" ./cmd/xq)
}
build_previous_cli 3c5475fb2a89b9fea17c8271277330c132eef15c legacy
build_previous_cli 8bc2a524ee0c3c7e0ea4083e80700a7e7d958d4b pre-guard
if [[ -x "$scratch/xq-legacy" ]]; then export XQ_OLD_BIN="$scratch/xq-legacy"; fi
if [[ -x "$scratch/xq-pre-guard" ]]; then export XQ_PRE_GUARD_BIN="$scratch/xq-pre-guard"; fi
if [[ $swift_only == false ]] && ! git cat-file -e '5ea0939^{commit}' 2>/dev/null; then
    echo "The Go suite skipped released-worker tests. Use a full clone to include them." >&2
fi
swift test --package-path gui --scratch-path "$scratch/swift"
