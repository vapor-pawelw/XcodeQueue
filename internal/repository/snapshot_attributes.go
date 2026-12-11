package repository

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type snapshotRule struct {
	lfs, normalize, toCRLF, noSymlinks bool
	unsupported                        string
}

var snapshotAttributes = []string{"filter", "working-tree-encoding", "ident", "text", "eol", "crlf"}

func snapshotRulesFor(ctx context.Context, source, builder, index string, paths []string) (map[string]snapshotRule, error) {
	fromSource, err := readSnapshotAttrs(ctx, source, "", paths)
	if err != nil {
		return nil, err
	}
	fromTree, err := readSnapshotAttrs(ctx, builder, index, paths)
	if err != nil {
		return nil, err
	}
	autoCRLF, err := snapshotConfig(ctx, builder, "core.autocrlf")
	if err != nil {
		return nil, err
	}
	if autoCRLF != "input" {
		autoCRLF, err = snapshotConfig(ctx, builder, "--type=bool", "core.autocrlf")
		if err != nil {
			return nil, err
		}
	}
	defaultEOL, err := snapshotConfig(ctx, builder, "core.eol")
	if err != nil {
		return nil, err
	}
	symlinks, err := snapshotConfig(ctx, builder, "--type=bool", "core.symlinks")
	if err != nil {
		return nil, err
	}
	result := make(map[string]snapshotRule, len(paths))
	for _, name := range paths {
		sourceAttrs, treeAttrs := fromSource[name], fromTree[name]
		rule := snapshotRule{noSymlinks: symlinks == "false"}
		for _, attributes := range []map[string]string{sourceAttrs, treeAttrs} {
			filter := attributes["filter"]
			switch {
			case filter == "lfs":
				rule.lfs = true
			case attrEnabled(filter):
				rule.unsupported = "filter=" + filter
			}
			switch {
			case attrEnabled(attributes["working-tree-encoding"]):
				rule.unsupported = "working-tree-encoding"
			case attrEnabled(attributes["ident"]):
				rule.unsupported = "ident"
			}
		}
		text, eol, crlf := treeAttrs["text"], treeAttrs["eol"], treeAttrs["crlf"]
		if text != "unspecified" {
			crlf = "unspecified" // Git consults the legacy crlf attribute only if text is unspecified.
		}
		if text != "unset" && crlf != "unset" {
			rule.normalize = attrEnabled(text) || attrEnabled(eol) || attrEnabled(crlf) || (autoCRLF != "" && autoCRLF != "false")
			rule.toCRLF = eol == "crlf" || (eol != "lf" && crlf != "input" &&
				(autoCRLF == "true" || (autoCRLF != "input" && defaultEOL == "crlf")))
			rule.toCRLF = rule.toCRLF && rule.normalize
		}
		result[name] = rule
	}
	return result, nil
}

func attrEnabled(value string) bool {
	return value != "" && value != "unset" && value != "unspecified"
}

func snapshotConfig(ctx context.Context, root string, args ...string) (string, error) {
	out, err := snapshotGit(ctx, root, "", nil, append([]string{"config", "--get"}, args...)...)
	if exitCode(err, 1) {
		return "", nil
	}
	return strings.ToLower(gitLine(out)), err
}

func readSnapshotAttrs(ctx context.Context, root, index string, paths []string) (map[string]map[string]string, error) {
	var input strings.Builder
	for _, name := range paths {
		input.WriteString(name)
		input.WriteByte(0)
	}
	args := []string{"check-attr", "-z", "--stdin"}
	if index != "" {
		args = append(args, "--cached")
	}
	raw, err := snapshotGit(ctx, root, index, strings.NewReader(input.String()), append(args, snapshotAttributes...)...)
	if err != nil {
		return nil, err
	}
	fields := snapshotRecords(raw)
	if len(fields) != 3*len(paths)*len(snapshotAttributes) {
		return nil, fmt.Errorf("unexpected Git attribute records")
	}
	result := make(map[string]map[string]string, len(paths))
	for i := 0; i < len(fields); i += 3 {
		name, attribute, value := fields[i], fields[i+1], fields[i+2]
		if !slices.Contains(snapshotAttributes, attribute) {
			return nil, fmt.Errorf("unexpected Git attribute %q on %q", attribute, name)
		}
		if result[name] == nil {
			result[name] = make(map[string]string, len(snapshotAttributes))
		}
		result[name][attribute] = value
	}
	return result, nil
}
