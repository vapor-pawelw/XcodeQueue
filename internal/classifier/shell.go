package classifier

import (
	"errors"
	"strings"
)

var errShellSyntax = errors.New("shell syntax is outside classifier coverage")

type word struct {
	text       string
	dynamic    bool
	assignment bool
}

type pipeline struct {
	commands [][]word
	next     string
}

// parseShell handles a flat list of pipelines. It deliberately leaves shell
// expansions, shell programs and unsupported grammar to a coverage diagnostic.
func parseShell(source string) ([]pipeline, error) {
	scanner := shellScanner{source: source}
	var (
		list        []pipeline
		commands    [][]word
		words       []word
		hasRedirect bool
	)
	for {
		scanner.skipSpaceAndComments()
		op := scanner.operator()
		switch op {
		case "redirect":
			hasRedirect = true
			scanner.skipSpaceAndComments()
			target, err := scanner.word()
			if err != nil {
				return nil, err
			}
			if target.dynamic {
				return nil, errShellSyntax
			}

		case "eof", ";", "\n", "&&", "||", "|", "|&":
			if len(words) == 0 && !hasRedirect {
				if op == "\n" {
					continue
				}
				if op == "eof" && len(commands) == 0 &&
					(len(list) == 0 || !conditional(list[len(list)-1].next)) {
					return list, nil
				}
				return nil, errShellSyntax
			}
			if len(words) > 0 && compoundKeyword(words[0].text) {
				return nil, errShellSyntax
			}
			commands = append(commands, words)
			words = nil
			hasRedirect = false
			if op == "|" || op == "|&" {
				continue
			}
			list = append(list, pipeline{commands: commands, next: op})
			commands = nil
			if op == "eof" {
				return list, nil
			}

		case "":
			w, err := scanner.word()
			if err != nil {
				return nil, err
			}
			words = append(words, w)

		default:
			return nil, errShellSyntax
		}
	}
}

func compoundKeyword(s string) bool {
	switch s {
	case "if", "then", "else", "elif", "fi", "while", "until", "do", "done",
		"for", "select", "case", "esac", "function", "{", "}", "[[", "]]", "!":
		return true
	}
	return false
}

func conditional(op string) bool {
	return op == "&&" || op == "||"
}

type shellScanner struct {
	source string
	pos    int
}

func (s *shellScanner) skipSpaceAndComments() {
	for s.pos < len(s.source) {
		switch {
		case strings.HasPrefix(s.source[s.pos:], "\\\n"):
			s.pos += 2
		case strings.ContainsRune(" \t", rune(s.source[s.pos])):
			s.pos++
		case s.source[s.pos] == '#':
			for s.pos < len(s.source) && s.source[s.pos] != '\n' {
				s.pos++
			}
		default:
			return
		}
	}
}

func (s *shellScanner) operator() string {
	if s.pos == len(s.source) {
		return "eof"
	}
	rest := s.source[s.pos:]
	switch {
	case strings.HasPrefix(rest, "<<"), strings.HasPrefix(rest, "<("),
		strings.HasPrefix(rest, ">("), strings.HasPrefix(rest, ";;"):
		return "unsupported"
	}
	for _, op := range []string{"&&", "||", "|&", ";", "\n", "|"} {
		if strings.HasPrefix(rest, op) {
			s.pos += len(op)
			return op
		}
	}
	if strings.ContainsRune("&()", rune(rest[0])) && !strings.HasPrefix(rest, "&>") {
		return "unsupported"
	}
	// A numeric file descriptor is part of the redirection only at a token boundary.
	offset := 0
	for offset < len(rest) && rest[offset] >= '0' && rest[offset] <= '9' {
		offset++
	}
	for _, redirect := range []string{"&>>", "&>", ">>", "<>", ">|", ">&", "<&", ">", "<"} {
		if strings.HasPrefix(rest[offset:], redirect) {
			if strings.HasPrefix(rest[offset:], "<<") || strings.HasPrefix(rest[offset:], "<(") ||
				strings.HasPrefix(rest[offset:], ">(") {
				return "unsupported"
			}
			s.pos += offset + len(redirect)
			return "redirect"
		}
	}
	return ""
}

func (s *shellScanner) word() (word, error) {
	start := s.pos
	var (
		value                 strings.Builder
		quote                 byte
		result                word
		plainAssignmentPrefix = true
	)
	for s.pos < len(s.source) {
		c := s.source[s.pos]
		if quote == 0 && strings.ContainsRune(" \t\n;&|<>()", rune(c)) {
			break
		}
		s.pos++
		if quote != '\'' && c == '\\' {
			if s.pos == len(s.source) {
				return word{}, errShellSyntax
			}
			next := s.source[s.pos]
			if quote == 0 || strings.ContainsRune("\"\\$`\n", rune(next)) {
				s.pos++
				if next != '\n' {
					value.WriteByte(next)
					plainAssignmentPrefix = false
				}
				continue
			}
		}
		switch {
		case c == quote:
			quote = 0
			continue
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
			plainAssignmentPrefix = false
			continue
		case quote != '\'' && c == '`':
			return word{}, errShellSyntax
		case quote != '\'' && c == '$':
			if s.pos < len(s.source) && strings.ContainsRune("({'\"", rune(s.source[s.pos])) {
				return word{}, errShellSyntax
			}
			result.dynamic = true
		case quote == 0 && strings.ContainsRune("*?[{", rune(c)):
			result.dynamic = true
		case quote == 0 && c == '~' && value.Len() == 0:
			result.dynamic = true
		case quote == 0 && c == '=' && plainAssignmentPrefix:
			result.assignment = shellName(value.String())
			plainAssignmentPrefix = false
		}
		if c == 0 {
			return word{}, errShellSyntax
		}
		value.WriteByte(c)
	}
	if quote != 0 || s.pos == start {
		return word{}, errShellSyntax
	}
	result.text = value.String()
	return result, nil
}

func shellName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return name != ""
}
