package classifier

import (
	"path/filepath"
	"strings"

	"xcodequeue/internal/model"
)

type invocation struct {
	argv             []word
	script           string
	external         bool
	opaque           bool
	changesDirectory bool
}

func unwrap(words []word) invocation {
	for len(words) > 0 && words[0].assignment {
		words = words[1:]
	}
	var external bool
	for len(words) > 0 {
		program := words[0]
		args := words[1:]
		// The account skill quotes HOME so spaces in the path are safe.
		// Treat that exact spelling like an absolute xq path without
		// evaluating shell expressions or skipping later commands.
		if program.dynamic && program.text != "$HOME/"+model.AccountHelper && program.text != "~/"+model.AccountHelper {
			return invocation{opaque: true}
		}
		switch filepath.Base(program.text) {
		case "env":
			var ok bool
			words, ok = envCommand(args)
			if !ok {
				return invocation{opaque: true}
			}
			external = true
		case "command":
			if program.text != "command" || external {
				return invocation{argv: words, external: external}
			}
			switch first(args) {
			case "-v", "-V":
				return invocation{}
			case "-p", "--":
				args = args[1:]
			}
			if strings.HasPrefix(first(args), "-") {
				return invocation{opaque: true}
			}
			words = args
		case "xcrun":
			var ok bool
			words, ok = xcrunCommand(args)
			if !ok {
				return invocation{opaque: true}
			}
			external = true
		case "bash", "sh", "zsh", "ksh", "dash", "fish":
			if isHelp(first(args)) {
				return invocation{}
			}
			if first(args) == "--" {
				args = args[1:]
			}
			if len(args) != 0 && staticOperand(args[0]) {
				return invocation{argv: words, script: args[0].text}
			}
			return invocation{opaque: true}
		case "builtin":
			if first(args) == "cd" && program.text == "builtin" && !external {
				return invocation{argv: args}
			}
			fallthrough
		case "eval", "source", ".", "pushd", "popd":
			if external || program.text != filepath.Base(program.text) {
				return invocation{argv: words, external: external}
			}
			return invocation{opaque: true, changesDirectory: true}
		case "sudo", "doas", "time", "exec", "nohup", "nice", "arch", "timeout",
			"setsid", "stdbuf":
			if isHelp(first(args)) {
				return invocation{}
			}
			return invocation{opaque: true}
		default:
			return invocation{argv: words, external: external}
		}
	}
	return invocation{}
}

func first(args []word) string {
	if len(args) == 0 {
		return ""
	}
	return args[0].text
}

func staticOperand(arg word) bool {
	return !arg.dynamic && arg.text != "" && !strings.HasPrefix(arg.text, "-")
}

func isHelp(arg string) bool {
	switch arg {
	case "-h", "--help", "-help", "-version", "--version":
		return true
	}
	return false
}

func envCommand(args []word) ([]word, bool) {
	for len(args) > 0 {
		arg := args[0].text
		switch {
		case arg == "-i" || arg == "-":
			args = args[1:]
		case arg == "-u" || arg == "--unset":
			if len(args) < 2 || !staticOperand(args[1]) {
				return nil, false
			}
			args = args[2:]
		case arg == "--":
			return skipEnvAssignments(args[1:]), true
		case strings.HasPrefix(arg, "--unset="):
			args = args[1:]
		case isHelp(arg):
			return nil, true
		case strings.HasPrefix(arg, "-"):
			return nil, false
		default:
			return skipEnvAssignments(args), true
		}
	}
	return nil, true
}

func skipEnvAssignments(args []word) []word {
	for len(args) > 0 {
		name, _, equals := strings.Cut(args[0].text, "=")
		if !equals || name == "" || (args[0].dynamic && !args[0].assignment) {
			break
		}
		args = args[1:]
	}
	return args
}

func xcrunCommand(args []word) ([]word, bool) {
	for len(args) > 0 {
		arg := args[0].text
		switch arg {
		case "-f", "--find", "--show-sdk-path", "--show-sdk-version",
			"--show-sdk-build-version", "--show-sdk-platform-path", "--show-sdk-platform-version":
			return nil, true
		case "--run", "-r", "--":
			return args[1:], true
		case "--sdk", "-sdk", "--toolchain", "-toolchain":
			if len(args) < 2 || !staticOperand(args[1]) {
				return nil, false
			}
			args = args[2:]
		case "--no-cache", "--verbose", "--log":
			args = args[1:]
		default:
			if isHelp(arg) {
				return nil, true
			}
			return args, !strings.HasPrefix(arg, "-")
		}
	}
	return nil, true
}

func isBuiltinTool(tool string) bool {
	return tool == "bazel" || tool == "steve" || tool == "xcodebuild"
}

func builtinAction(tool string, args []word) (Action, bool) {
	switch tool {
	case "xcodebuild":
		return xcodeAction(args)
	case "bazel", "steve":
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if isHelp(arg.text) {
				return "", false
			}
			if startupOptionValue(tool, arg.text) {
				i++
				continue
			}
			if arg.dynamic {
				return "", true
			}
			if !strings.HasPrefix(arg.text, "-") {
				if helpArgument(args[i+1:]) {
					return "", false
				}
				return subcommandAction(tool, arg.text), false
			}
		}
	}
	return "", false
}

func startupOptionValue(tool, option string) bool {
	if tool != "bazel" {
		return false
	}
	switch option {
	case "--bazelrc", "--output_base", "--output_user_root", "--install_base",
		"--server_javabase", "--host_jvm_args",
		"--command_port", "--connect_timeout_secs", "--digest_function",
		"--local_startup_timeout_secs", "--max_idle_secs", "--io_nice_level",
		"--invocation_policy", "--failure_detail_out":
		return true
	}
	return false
}

func helpArgument(args []word) bool {
	for _, arg := range args {
		if arg.text == "--" {
			return false
		}
		if isHelp(arg.text) {
			return true
		}
	}
	return false
}

func subcommandAction(tool, arg string) Action {
	switch arg {
	case "build":
		return Build
	case "test":
		return Test
	case "run":
		return Launch
	case "coverage":
		if tool == "bazel" {
			return Test
		}
	case "mobile-install":
		if tool == "bazel" {
			return Launch
		}
	case "launch":
		if tool == "steve" {
			return Launch
		}
	case "generate":
		if tool == "steve" {
			return Generate
		}
	}
	return ""
}

func xcodeAction(args []word) (Action, bool) {
	action := Build // xcodebuild defaults to build when no action is specified.
	var dynamic, clean, explicit bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if xcodeOptionValue(arg.text) {
			i++
			continue
		}
		if arg.dynamic && !arg.assignment {
			dynamic = true
			continue
		}
		switch arg.text {
		case "-help", "--help", "-h", "-usage", "-version", "--version",
			"-list", "-showBuildSettings", "-showBuildSettingsForIndex",
			"-showdestinations", "-showsdks", "-showTestPlans", "-find-executable",
			"-find-library", "-checkFirstLaunchStatus":
			return "", false
		case "test", "test-without-building", "build-for-testing":
			action, explicit = Test, true
		case "-resolvePackageDependencies", "-downloadPlatform", "-create-xcframework":
			action, explicit = Generate, true
		case "build", "archive", "install", "analyze", "docbuild", "-exportArchive",
			"-exportLocalizations", "-importLocalizations":
			explicit = true
		case "clean":
			clean = true
		}
	}
	if clean && !explicit {
		return "", dynamic
	}
	if explicit {
		return action, false
	}
	if dynamic {
		return "", true
	}
	return action, false
}

func xcodeOptionValue(option string) bool {
	switch option {
	case "-project", "-workspace", "-scheme", "-target", "-configuration", "-sdk",
		"-arch", "-destination", "-destination-timeout", "-derivedDataPath",
		"-resultBundlePath", "-resultStreamPath", "-archivePath", "-exportPath",
		"-exportOptionsPlist", "-clonedSourcePackagesDirPath", "-packageCachePath",
		"-testPlan", "-xctestrun", "-xcconfig", "-toolchain", "-jobs",
		"-only-testing", "-skip-testing", "-testLanguage", "-testRegion",
		"-parallel-testing-enabled", "-parallel-testing-worker-count",
		"-maximum-concurrent-test-simulator-destinations", "-maximum-concurrent-test-device-destinations",
		"-test-iterations", "-test-enumeration-style",
		"-test-enumeration-format", "-test-enumeration-output-path":
		return true
	}
	return false
}
