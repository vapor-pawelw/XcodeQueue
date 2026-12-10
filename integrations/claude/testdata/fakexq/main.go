// Command fakexq stands in for `xq hook classify` in adapter tests. It runs the
// shared classifier with one registered worktree given by FAKEXQ_WORKTREE.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/classifier"
)

func main() {
	if len(os.Args) != 3 || os.Args[1] != "hook" || os.Args[2] != "classify" {
		fmt.Fprintln(os.Stderr, "usage: xq hook classify")
		os.Exit(2)
	}
	root := os.Getenv("FAKEXQ_WORKTREE")
	resolve := func(_ context.Context, cwd string) (*classifier.Rules, error) {
		if cwd != root && !strings.HasPrefix(cwd, root+string(filepath.Separator)) {
			return nil, nil
		}
		return &classifier.Rules{Worktree: root, Cwd: cwd}, nil
	}
	if err := classifier.RunHook(context.Background(), os.Stdin, os.Stdout, resolve); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
