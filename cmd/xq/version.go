package main

import (
	"encoding/hex"
	"runtime/debug"
	"strings"
	"time"
)

// Go can omit VCS settings in a linked worktree, where .git is a file.
// build-app.sh supplies git log -1 --format=%H@%cI at link time instead.
// Never consult the repository where the user is running xq.
var sourceStamp string

func version() string {
	if sourceStamp != "" {
		revision, stamp, _ := strings.Cut(sourceStamp, "@")
		return sourceVersion(revision, stamp)
	}
	// Go can record VCS settings from a repository surrounding an extracted
	// archive without finding a version for the xcodequeue module itself.
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	var revision, stamp string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.time":
			stamp = s.Value
		}
	}
	return sourceVersion(revision, stamp)
}

func sourceVersion(revision, stamp string) string {
	if len(revision) < 12 {
		return "dev"
	}
	if _, err := hex.DecodeString(revision); err != nil {
		return "dev"
	}
	date := "dev"
	if t, err := time.Parse(time.RFC3339, stamp); err == nil {
		date = t.UTC().Format("2006.1.2")
	}
	return date + " (" + revision[:12] + ")"
}
