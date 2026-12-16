package process

import (
	"os"
	"slices"
	"strings"
)

// JobEnvVar carries the job ID into every launched child. Descendants inherit
// it, which lets Inspect find processes from an interrupted launch or ones that
// left the process group. Nested tooling can also use it to detect that it is
// already running inside a queued job.
const JobEnvVar = "XQ_JOB_ID"

// DefaultEnvNames is the documented build environment allowlist. Only these
// variables, any LC_* locale variable and Options.ExtraEnvNames pass from the
// worker's environment to the child. Values are never written to state or logs.
var DefaultEnvNames = []string{
	"PATH",
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"TMPDIR",
	"LANG",
	"TZ",
	"DEVELOPER_DIR", // Xcode selection, e.g. for xcodebuild and xcrun.
	"SSH_AUTH_SOCK", // Agent socket path for dependency fetches over SSH.
}

// These settings apply to the job and its wrappers, never to the user's
// Xcode session. Keep process supervision independent of tool support.
var fixedEnv = []string{
	"NSUnbufferedIO=YES", // Flush Foundation output to the log pipe.
	// Ask ibtool and actool to run directly. A shared ibtoold can otherwise
	// retain the first job's marker across unrelated builds.
	"IBToolNeverDeque=1",
	// Bind the build service lifetime to its client, including clients
	// launched by wrappers. Older toolchains use the XCBuild spelling.
	"SWIFTBUILD_LAUNCH_IN_PROCESS=YES",
	"XCBUILD_LAUNCH_IN_PROCESS=YES",
}

func buildEnv(base []string, extra []string, jobID string) []string {
	allowed := func(name string) bool {
		switch name {
		case "XQ_BUILDER_SLOT", "XQ_BUILDER_ROOT", "XQ_SLOT_OUTPUT_DIR", "XQ_BAZEL_OUTPUT_BASE":
			return false
		}
		return strings.HasPrefix(name, "LC_") ||
			slices.Contains(DefaultEnvNames, name) || slices.Contains(extra, name)
	}
	if base == nil {
		base = os.Environ()
	}
	values := map[string]string{}
	var order []string
	set := func(name, value string) {
		if _, ok := values[name]; !ok {
			order = append(order, name)
		}
		values[name] = value
	}
	for _, kv := range base {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" || name == JobEnvVar || !allowed(name) {
			continue
		}
		set(name, value)
	}
	for _, kv := range fixedEnv {
		name, value, _ := strings.Cut(kv, "=")
		set(name, value)
	}
	set(JobEnvVar, jobID)
	env := make([]string, 0, len(order))
	for _, name := range order {
		env = append(env, name+"="+values[name])
	}
	return env
}
