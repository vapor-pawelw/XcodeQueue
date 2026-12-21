package process

import (
	"context"
	"errors"
	"strings"

	"xcodequeue/internal/process/bazelrpc"
)

// Only fixed codes leave the probe. Never include a path, argument, PID,
// environment, connection record or an underlying OS error in a support report.
type bazelMismatch string

func (m bazelMismatch) Error() string {
	message := bazelrpc.ErrIdentity.Error()
	switch m {
	case checkClientEvidence:
		message = "XQ could not confirm the original launch and recorded Bazel client"
	case checkNonJava:
		message = "XQ could not confirm that all extra job processes exited"
	case checkProcessesChanged:
		message = "The job processes changed while XQ waited for helpers to exit"
	case checkRescan:
		message = "The job processes changed during the Bazel check"
	case checkServerSet:
		message = "The Bazel servers changed during verification"
	}
	return message + " [bazel:" + string(m) + "]"
}

func (m bazelMismatch) Unwrap() error { return bazelrpc.ErrIdentity }

func bazelReason(err error) string {
	var m bazelMismatch
	var r *bazelRecordError
	var client *clientRecordMismatch
	switch {
	case err == nil:
		return "matched"
	case errors.As(err, &m):
		return string(m)
	case errors.As(err, &r):
		return r.code
	case errors.As(err, &client):
		return "later_or_stale_client"
	case errors.Is(err, bazelrpc.ErrBusy):
		return "client_connected"
	case errors.Is(err, bazelrpc.ErrReply):
		return bazelrpc.ReplyCode(err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "interrupted"
	case errors.Is(err, bazelrpc.ErrIdentity):
		return "identity_unspecified"
	}
	return "unverified"
}

// Historical messages can contain arbitrary command text. Match only
// diagnostics that XQ itself knows how to emit. Never copy their contents.
func bazelExitReason(message string) string {
	if message == "daemon tool interrupted, Bazel server verification requires a completed client" ||
		strings.HasSuffix(message, "Bazel completion check: Bazel client completion is uncertain") {
		return string(checkCompletion)
	}
	for _, m := range bazelChecks {
		if strings.Contains(message, m.Error()) {
			return string(m)
		}
	}
	if strings.Contains(message, bazelrpc.ErrReply.Error()) {
		return bazelrpc.RecordedReplyCode(message)
	}
	for _, err := range []error{bazelrpc.ErrBusy, bazelrpc.ErrIdentity} {
		if strings.Contains(message, err.Error()) {
			return bazelReason(err)
		}
	}
	return "not_recorded"
}

var bazelChecks []bazelMismatch

// Register at package initialization, before any worker or report can run.
func identityCheck(code string) bazelMismatch {
	m := bazelMismatch(code)
	bazelChecks = append(bazelChecks, m)
	return m
}

var (
	checkCompletion       = identityCheck("client_completion")
	checkClientEvidence   = identityCheck("client_evidence")
	checkClientTime       = identityCheck("client_time")
	checkSurvivorTime     = identityCheck("survivor_time")
	checkBuilder          = identityCheck("builder_identity")
	checkProcessList      = identityCheck("process_list")
	checkProcessesChanged = identityCheck("processes_changed")
	checkRescan           = identityCheck("processes_changed_after_command")
	checkServerSet        = identityCheck("servers_changed_after_command")
	checkProcessCwd       = identityCheck("process_cwd")
	checkNonJava          = identityCheck("marked_non_java")
	checkServerParent     = identityCheck("jvm_parent")
	checkServerGroup      = identityCheck("jvm_group")
	checkServerSession    = identityCheck("jvm_session")
	checkServerState      = identityCheck("jvm_exiting")
	checkServerArgs       = identityCheck("jvm_arguments")
	checkServerChanged    = identityCheck("jvm_changed")
	checkExecutable       = identityCheck("jvm_executable")
	checkWorkspaceCwd     = identityCheck("workspace_cwd")
	checkJava             = identityCheck("embedded_java")
	checkJavaPath         = identityCheck("java_path")
	checkPIDRecord        = identityCheck("server_pid_file")
	checkArgvRecord       = identityCheck("server_cmdline")
	checkJarFlag          = identityCheck("jar_flag")
	checkLayoutFlags      = identityCheck("layout_flags")
	checkProduct          = identityCheck("product_name")
	checkArgv0            = identityCheck("jvm_title")
	checkJar              = identityCheck("server_jar")
	checkWorkspace        = identityCheck("workspace_root")
	checkInstall          = identityCheck("install_link")
	checkServerDir        = identityCheck("server_directory")
	checkServerOwner      = identityCheck("server_directory_access")
	checkServerInfo       = identityCheck("server_info_file")
	checkServerInfoOwner  = identityCheck("server_info_access")
	checkServerInfoSize   = identityCheck("server_info_size")
	checkServerInfoRead   = identityCheck("server_info_read")
	checkServerInfoChange = identityCheck("server_info_changed")
	checkServerInfoParse  = identityCheck("server_info_format")
	checkFDList           = identityCheck("socket_list")
	checkFDLimit          = identityCheck("socket_limit")
	checkFDRead           = identityCheck("socket_read")
	checkFDSize           = identityCheck("socket_record_size")
	checkListener         = identityCheck("socket_listener")
	checkBasePath         = identityCheck("output_base_path")
	checkStartupFile      = identityCheck("startup_record")
	checkWorkspaceFile    = identityCheck("workspace_record")
	checkDial             = identityCheck("socket_connect")
)

// Retired-server checks retain their operator-facing guidance. Only the
// fixed diagnostic code belongs in a shareable report.
type bazelRecordError struct{ code, message string }

func (e *bazelRecordError) Error() string { return e.message }
