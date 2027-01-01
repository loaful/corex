package app

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// jobAncestors is the process tree of a LaunchAgent's `me`.
func jobAncestors() ([]proc, error) {
	return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "me"}, {PID: 1, Name: "launchd"}}, nil
}

// tree is every file under dir with its content's digest, or its type when it
// is no regular file: amq keeps a waker's socket in its agent's mailbox.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			out[p] = d.Type().String()
			return nil
		}
		b, err := os.ReadFile(p)
		out[p] = fmt.Sprintf("%x", sha256.Sum256(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// unfence is cmd as a pane runs it, after the fence bootstrap a launch
// carries (fenceLaunch), when it carries one.
func unfence(cmd []string) []string {
	if len(cmd) >= 7 && cmd[1] == "__internal" && cmd[2] == FenceVerb && cmd[5] == "--" {
		return cmd[6:]
	}
	return cmd
}

// lanePrefix reports whether cmd, as a launched pane runs it, carries the
// launch env withLaunchEnv sets: the adapter's own launch, never a marker the
// environment supplies.
func lanePrefix(cmd []string) bool {
	cmd = unfence(cmd)
	if len(cmd) < 2 || cmd[0] != "env" {
		return false
	}
	for _, a := range cmd[1:] {
		if a == LaunchModelEnv+"=" || len(a) > len(LaunchModelEnv)+1 && a[:len(LaunchModelEnv)+1] == LaunchModelEnv+"=" {
			return true
		}
		if !strings.Contains(a, "=") {
			break
		}
	}
	return false
}
