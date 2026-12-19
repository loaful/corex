package logs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/corex/internal/fault"
)

// An --out inside the state directory is refused by the directory's
// identity, not its spelling: on a case-insensitive volume <x>/STATE is
// <x>/state, and nothing is written there.
func TestExportRefusesTheStateDirectoryByIdentity(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(state, "logs", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	d := openDir(t, filepath.Join(state, "logs"))
	other := filepath.Join(base, "STATE")
	if _, err := os.Stat(other); err != nil {
		other = filepath.Join(base, "alias") // a case-sensitive volume: a symlink alias instead
		if err := os.Symlink(state, other); err != nil {
			t.Fatal(err)
		}
	}
	for _, out := range []string{
		filepath.Join(other, "bundle.tar.gz"),
		filepath.Join(other, "logs", "sub", "bundle.tar.gz"),
		filepath.Join(state, "logs", "..", "bundle.tar.gz"),
		other,
	} {
		for _, dry := range []bool{true, false} {
			_, err := Export(ExportRequest{Logs: d, StateHome: state, Out: out, DryRun: dry})
			var f *fault.Error
			if !errors.As(err, &f) || f.Code != fault.FailedPrecondition {
				t.Errorf("--out %s (dry %v): %v, want failed_precondition", out, dry, err)
			}
		}
	}
	for _, p := range []string{"bundle.tar.gz", "logs/sub/bundle.tar.gz"} {
		if _, err := os.Lstat(filepath.Join(state, p)); !os.IsNotExist(err) {
			t.Errorf("wrote %s inside the state directory", p)
		}
	}
	// Outside it, the bundle is made, 0600.
	out := filepath.Join(base, "ok.tar.gz")
	if res, err := Export(ExportRequest{Logs: d, StateHome: state, Out: out}); err != nil || !res.Written {
		t.Fatalf("export: %+v %v", res, err)
	}
	if st, err := os.Stat(out); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("bundle: %v", err)
	}
}

// An --out directory outside the state directory when it was checked, then
// renamed into it before the bundle is written, gets no bundle: the opened
// directory's ancestry is checked again right before the file is made.
func TestExportRefusesADirectoryMovedIntoTheStateDirectory(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	outside := filepath.Join(base, "outside")
	for _, p := range []string{filepath.Join(state, "logs"), outside} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dest, err := openOut(filepath.Join(outside, "bundle.tar.gz"), state)
	if err != nil {
		t.Fatal(err)
	}
	defer dest.close()
	moved := filepath.Join(state, "logs", "moved")
	if err := os.Rename(outside, moved); err != nil {
		t.Fatal(err)
	}
	_, err = dest.write(Manifest{})
	var f *fault.Error
	if !errors.As(err, &f) || f.Code != fault.FailedPrecondition || f.Details["reason"] != "inside_state_dir" {
		t.Errorf("write after the move: %v, want failed_precondition inside_state_dir", err)
	}
	if _, err := os.Lstat(filepath.Join(moved, "bundle.tar.gz")); !os.IsNotExist(err) {
		t.Errorf("the bundle was written inside the state directory: %v", err)
	}
}
