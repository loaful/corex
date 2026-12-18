package main

import (
	"testing"
)

// epic diff of an Epic with no worktree slot left is not_found (exit 4),
// and a patch cap outside its range is invalid input, before any read.
func TestEpicDiffCLI(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	if code, env := machine(t, "epic", "diff", s, "--hub", t.TempDir()); code != 4 || env.code() != "not_found" {
		t.Errorf("an Epic with no worktree: exit %d %+v", code, env.Error)
	}
	for _, v := range []string{"0", "1048577"} {
		if code, env := machine(t, "epic", "diff", s, "--patch", "--max-patch-bytes", v); code != 2 || env.code() != "invalid_input" {
			t.Errorf("--max-patch-bytes %s: exit %d %+v", v, code, env.Error)
		}
	}
}
