package classifier

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

const blockMessage = "Use XcodeQueue for this %s command. The source directory is %q. Submit the same argv there or pass `-C DIR` before the xq subcommand. " +
	"For local HEAD only, use `xq run -- PROGRAM ARG...`. " +
	"For current edits to indexed files, use `xq run --snapshot -- PROGRAM ARG...` from a task checkout separate from all builders. " +
	"With `--snapshot`, add `--include PATH` before `--` for each reviewed untracked file. Use a literal path relative to the worktree root."

type directory struct {
	path      string
	alternate string
	uncertain bool
}

func mergeDirs(a, b directory) directory {
	if a == b {
		return a
	}
	alternate := b.path
	if a.path == b.path {
		alternate = b.alternate
	}
	if alternate == "" || alternate == a.path {
		alternate = a.alternate
	}
	return directory{path: a.path, alternate: alternate, uncertain: true}
}

type classification struct {
	ctx     context.Context
	resolve Resolver
	cache   map[string]*Rules
	verdict Verdict
}

func classify(ctx context.Context, source, cwd string, resolve Resolver) (Verdict, error) {
	scan := classification{
		ctx: ctx, resolve: resolve, cache: make(map[string]*Rules),
		verdict: Verdict{SchemaVersion: SchemaVersion, Decision: Pass},
	}
	current := directory{path: cwd}
	list, err := parseShell(source)
	if err != nil {
		err = scan.coverage(current, "unsupported_shell_syntax", err.Error())
		return scan.verdict, err
	}
	var success, failure directory
	var previous string
	for _, pipe := range list {
		switch previous {
		case "&&":
			current = success
		case "||":
			current = failure
		case ";", "\n":
			current = mergeDirs(success, failure)
		}
		nextSuccess, nextFailure := current, current
		for _, command := range pipe.commands {
			invocation := unwrap(command)
			after, err := scan.inspect(invocation, current)
			if err != nil || scan.verdict.Decision == Block {
				return scan.verdict, err
			}
			if len(pipe.commands) == 1 {
				nextSuccess = after
				// Built-ins such as source can change directory even on failure.
				if invocation.changesDirectory {
					nextFailure = after
				}
			}
		}
		switch previous {
		case "&&":
			nextFailure = mergeDirs(nextFailure, failure)
		case "||":
			nextSuccess = mergeDirs(nextSuccess, success)
		}
		success, failure = nextSuccess, nextFailure
		previous = pipe.next
	}
	return scan.verdict, nil
}

func (s *classification) rules(cwd string) (*Rules, error) {
	if cached, ok := s.cache[cwd]; ok {
		return cached, nil
	}
	rules, err := s.resolve(s.ctx, cwd)
	if err != nil {
		return nil, fmt.Errorf("resolve hook repository: %w", err)
	}
	s.cache[cwd] = rules
	return rules, nil
}

func (s *classification) coverage(cwd directory, code, message string) error {
	if s.verdict.Diagnostic != nil {
		return nil
	}
	for _, path := range []string{cwd.path, cwd.alternate} {
		if path == "" {
			continue
		}
		rules, err := s.rules(path)
		if err != nil {
			return err
		}
		if rules != nil {
			s.verdict.Diagnostic = &Diagnostic{Code: code, Message: message}
			break
		}
	}
	return nil
}

func (s *classification) inspect(command invocation, cwd directory) (directory, error) {
	if command.opaque {
		if command.changesDirectory {
			cwd.uncertain = true
		}
		return cwd, s.coverage(cwd, "unsupported_wrapper", "The hook could not inspect an indirect shell command.")
	}
	if len(command.argv) == 0 {
		return cwd, nil
	}
	executable := command.argv[0].text
	args := command.argv[1:]
	if executable == "cd" && !command.external {
		return s.changeDirectory(args, cwd)
	}

	tool := filepath.Base(executable)
	if tool == "xq" {
		return cwd, nil
	}
	action, dynamic := builtinAction(tool, args)
	script := command.script
	if script == "" && strings.ContainsRune(executable, filepath.Separator) && !isBuiltinTool(tool) {
		script = executable
	}
	if script == "" && action == "" && !dynamic {
		return cwd, nil
	}
	if cwd.uncertain {
		return cwd, s.coverage(cwd, "unknown_working_directory", "The hook could not determine the command's working directory.")
	}
	rules, err := s.rules(cwd.path)
	if err != nil || rules == nil {
		return cwd, err
	}
	if dynamic {
		return cwd, s.coverage(cwd, "unsupported_shell_syntax", "The hook could not determine the tool's action from a shell expansion.")
	}
	if script != "" {
		if helpArgument(args) {
			return cwd, nil
		}
		scriptCwd := rules.Cwd
		if scriptCwd == "" {
			scriptCwd = cwd.path
		}
		relative, err := filepath.Rel(rules.Worktree, absolutePath(scriptCwd, script))
		if err != nil || !filepath.IsLocal(relative) {
			return cwd, nil
		}
		tool = filepath.ToSlash(relative)
		action = rules.Scripts[tool]
		if action == "" && command.script != "" {
			return cwd, s.coverage(cwd, "unsupported_wrapper", "The hook could not inspect a shell script without a configured action.")
		}
	}
	if action != "" {
		s.verdict.Decision = Block
		s.verdict.Match = &Match{Tool: tool, Action: action, Cwd: cwd.path}
		source := rules.Cwd
		if source == "" {
			source = cwd.path
		}
		s.verdict.Message = fmt.Sprintf(blockMessage, action, source)
	}
	return cwd, nil
}

func absolutePath(cwd, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(cwd, path)
}

func (s *classification) changeDirectory(args []word, cwd directory) (directory, error) {
	if len(args) > 0 && args[0].text == "--" && !args[0].dynamic {
		args = args[1:]
	}
	if len(args) != 1 || args[0].dynamic || args[0].text == "" ||
		strings.HasPrefix(args[0].text, "-") {
		cwd.uncertain = true
		return cwd, s.coverage(cwd, "unknown_working_directory", "The hook could not resolve the shell directory change.")
	}
	if cwd.uncertain && !filepath.IsAbs(args[0].text) {
		return cwd, nil
	}
	return directory{path: absolutePath(cwd.path, args[0].text)}, nil
}
