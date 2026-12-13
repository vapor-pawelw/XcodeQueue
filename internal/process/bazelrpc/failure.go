package bazelrpc

import (
	"errors"
	"strings"
)

// Keep request and response data, including server-provided error text,
// out of logs and reports. The codes only name the failed local check.
type replyFailure uint8

const (
	requestDisabled replyFailure = iota
	commandTransport
	commandDeadline
	commandHeaders
	commandRead
	commandLimit
	commandStatus
	commandFrame
	commandIdentity
	commandExit
	commandPID
	commandIncomplete
)

var replyCodes = [...]string{
	requestDisabled:   "command_disabled",
	commandTransport:  "command_transport",
	commandDeadline:   "command_deadline",
	commandHeaders:    "command_headers",
	commandRead:       "command_read",
	commandLimit:      "command_size",
	commandStatus:     "command_status",
	commandFrame:      "command_frame",
	commandIdentity:   "command_identity",
	commandExit:       "command_exit",
	commandPID:        "command_pid",
	commandIncomplete: "command_incomplete",
}

func (e replyFailure) Error() string { return ErrReply.Error() + " [bazel:" + replyCodes[e] + "]" }
func (e replyFailure) Unwrap() error { return ErrReply }

// ReplyCode returns a fixed category even for an older, unqualified refusal.
func ReplyCode(err error) string {
	var failure replyFailure
	if errors.As(err, &failure) {
		return replyCodes[failure]
	}
	return "command_reply"
}

// RecordedReplyCode recognizes only complete diagnostics emitted here.
func RecordedReplyCode(message string) string {
	for i, code := range replyCodes {
		if strings.Contains(message, replyFailure(i).Error()) {
			return code
		}
	}
	return "command_reply"
}
