package process

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"xcodequeue/internal/ports"
)

// The supervisor records daemon tools observed in the job's group or among
// marked survivors in <JobID>.daemons beside the log. It atomically replaces
// and syncs the file as soon as a new tool is observed. Inspect reads this
// evidence even after a worker restart or log rotation.

const evidenceSuffix = ".daemons"

func evidencePath(loc ports.LogLocation) (string, error) {
	path, err := LogPath(loc)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, ".log") + evidenceSuffix, nil
}

// readEvidence returns the recorded daemon tools, or none when no evidence
// exists. Any other failure is an error so callers fail closed.
func readEvidence(loc ports.LogLocation) ([]string, error) {
	path, err := evidencePath(loc)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read daemon evidence: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("read daemon evidence: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return nil, fmt.Errorf("daemon evidence %s is not a small regular file", path)
	}
	data := make([]byte, info.Size())
	if _, err := f.ReadAt(data, 0); err != nil && info.Size() > 0 {
		return nil, fmt.Errorf("read daemon evidence: %w", err)
	}
	var tools []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		if tool := string(bytes.TrimSpace(line)); tool != "" {
			tools = addTool(tools, tool)
		}
	}
	if len(tools) == 0 {
		// The file is only ever written with at least one tool.
		return nil, fmt.Errorf("daemon evidence %s is empty or damaged", path)
	}
	return tools, nil
}

// writeEvidence atomically replaces the evidence with tools and syncs the file
// and its directory, so a crash leaves either the previous or the new set.
func writeEvidence(loc ports.LogLocation, tools []string) error {
	path, err := evidencePath(loc)
	if err != nil {
		return err
	}
	return writeJobEvidence(path, []byte(strings.Join(tools, "\n")+"\n"))
}

func writeJobEvidence(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".evidence-*")
	if err != nil {
		return fmt.Errorf("write daemon evidence: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr == nil {
		werr = syncDir(dir)
	}
	if werr != nil {
		return fmt.Errorf("write daemon evidence: %w", werr)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func addTool(tools []string, tool string) []string {
	if slices.Contains(tools, tool) {
		return tools
	}
	tools = append(tools, tool)
	slices.Sort(tools)
	return tools
}
