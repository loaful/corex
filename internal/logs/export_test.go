package logs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/corex/internal/fault"
)

// An --out inside the state directory is refused by the directory's
// identity, not its spelling: a case variant on a case-insensitive volume
// (<x>/STATE), or a symlink resolving to or inside the state directory,
// fails with failed_precondition (inside_state_dir) and writes nothing there.
func TestExportRefusesTheStateDirectoryByIdentity(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(state, "logs", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	existingLog := filepath.Join(state, "logs", "hooks.log")
	if err := os.WriteFile(existingLog, []byte("2026-12-18T10:00:00Z ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := openDir(t, filepath.Join(state, "logs"))

	// Symlinks to the state directory and targets inside it, both inside and
	// outside base, are exercised on every filesystem (macOS and Linux).
	extBase := t.TempDir()
	alias := filepath.Join(base, "alias")
	relAlias := filepath.Join(base, "rel-alias")
	subAlias := filepath.Join(base, "sub-alias")
	chained := filepath.Join(base, "chained-alias")
	extAlias := filepath.Join(extBase, "ext-alias")
	extSubAlias := filepath.Join(extBase, "ext-sub-alias")
	fileAlias := filepath.Join(base, "file-alias")
	danglingAlias := filepath.Join(base, "dangling-alias")
	deepDanglingAlias := filepath.Join(base, "deep-dangling-alias")
	danglingMid := filepath.Join(base, "dangling-mid")
	viaDanglingMid := filepath.Join(base, "via-dangling-mid")
	for _, link := range [][2]string{
		{state, alias},
		{"state", relAlias},
		{filepath.Join(state, "logs", "sub"), subAlias},
		{subAlias, chained},
		{state, extAlias},
		{filepath.Join(state, "logs", "sub"), extSubAlias},
		{existingLog, fileAlias},
		{filepath.Join(state, "logs", "new.tar.gz"), danglingAlias},
		{filepath.Join(state, "logs", "missing", "new.tar.gz"), deepDanglingAlias},
		{filepath.Join(state, "logs", "missing"), danglingMid},
		{filepath.Join(danglingMid, "new.tar.gz"), viaDanglingMid},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}

	outs := []string{
		filepath.Join(state, "logs", "..", "bundle.tar.gz"),
		alias,
		filepath.Join(alias, "bundle.tar.gz"),
		filepath.Join(alias, "logs", "sub", "bundle.tar.gz"),
		relAlias,
		filepath.Join(relAlias, "bundle.tar.gz"),
		subAlias,
		filepath.Join(subAlias, "bundle.tar.gz"),
		chained,
		filepath.Join(chained, "bundle.tar.gz"),
		extAlias,
		filepath.Join(extAlias, "bundle.tar.gz"),
		extSubAlias,
		filepath.Join(extSubAlias, "bundle.tar.gz"),
		fileAlias,
		danglingAlias,
		deepDanglingAlias,
		viaDanglingMid,
	}
	// On a case-insensitive volume, also test the case variant (<base>/STATE).
	if variant := filepath.Join(base, "STATE"); func() bool { _, err := os.Stat(variant); return err == nil }() {
		outs = append(outs,
			variant,
			filepath.Join(variant, "bundle.tar.gz"),
			filepath.Join(variant, "logs", "sub", "bundle.tar.gz"),
		)
	}

	for _, out := range outs {
		for _, dry := range []bool{true, false} {
			_, err := Export(ExportRequest{Logs: d, StateHome: state, Out: out, DryRun: dry})
			var f *fault.Error
			if !errors.As(err, &f) || f.Code != fault.FailedPrecondition || f.Details["reason"] != "inside_state_dir" {
				t.Errorf("--out %s (dry %v): %v, want failed_precondition inside_state_dir", out, dry, err)
			}
		}
	}
	for _, p := range []string{"bundle.tar.gz", "logs/sub/bundle.tar.gz", "logs/new.tar.gz", "logs/missing"} {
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

// Symlinks pointing outside the state directory are still refused cleanly
// with conflict (exists), never followed or overwritten, including when a
// symlink is planted after openOut and before write.
func TestExportRefusesSymlinksOutsideStateWithConflict(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	outside := filepath.Join(base, "outside")
	for _, p := range []string{filepath.Join(state, "logs", "sub"), outside} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d := openDir(t, filepath.Join(state, "logs"))

	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	danglingTarget := filepath.Join(outside, "dangling-target.tar.gz")
	escapedTarget := filepath.Join(outside, "escaped-target.tar.gz")
	outsideDir := filepath.Join(outside, "dir")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}

	fileLink := filepath.Join(base, "link-file")
	dirLink := filepath.Join(base, "link-dir")
	danglingLink := filepath.Join(base, "link-dangling")
	loopLink := filepath.Join(base, "link-loop")
	escapeLink := filepath.Join(base, "link-escape")
	for _, link := range [][2]string{
		{victim, fileLink},
		{outsideDir, dirLink},
		{danglingTarget, danglingLink},
		{loopLink, loopLink},
		{state + "/logs/sub/../../../outside/escaped-target.tar.gz", escapeLink},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}

	for _, out := range []string{fileLink, dirLink, danglingLink, loopLink, escapeLink} {
		for _, dry := range []bool{true, false} {
			_, err := Export(ExportRequest{Logs: d, StateHome: state, Out: out, DryRun: dry})
			var f *fault.Error
			if !errors.As(err, &f) || f.Code != fault.Conflict || f.Details["reason"] != "exists" {
				t.Errorf("--out %s (dry %v): %v, want conflict exists", out, dry, err)
			}
		}
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep-me" {
		t.Errorf("victim modified: %q %v", b, err)
	}
	for _, untouched := range []string{danglingTarget, escapedTarget} {
		if _, err := os.Lstat(untouched); !os.IsNotExist(err) {
			t.Errorf("dangling target %s was created: %v", untouched, err)
		}
	}

	// Planting a symlink at d.name between openOut and write: one pointing into
	// state is refused with inside_state_dir, one pointing outside with exists.
	raceState := filepath.Join(outside, "race-state.tar.gz")
	dest1, err := openOut(raceState, state)
	if err != nil {
		t.Fatal(err)
	}
	defer dest1.close()
	raceStateTarget := filepath.Join(state, "race.tar.gz")
	if err := os.Symlink(raceStateTarget, raceState); err != nil {
		t.Fatal(err)
	}
	_, err = dest1.write(Manifest{})
	var f *fault.Error
	if !errors.As(err, &f) || f.Code != fault.FailedPrecondition || f.Details["reason"] != "inside_state_dir" {
		t.Errorf("write after planting state symlink: %v, want failed_precondition inside_state_dir", err)
	}
	if _, err := os.Lstat(raceStateTarget); !os.IsNotExist(err) {
		t.Errorf("wrote through planted state symlink: %v", err)
	}

	raceOutside := filepath.Join(outside, "race-outside.tar.gz")
	dest2, err := openOut(raceOutside, state)
	if err != nil {
		t.Fatal(err)
	}
	defer dest2.close()
	raceOutsideTarget := filepath.Join(outside, "race-outside-target.tar.gz")
	if err := os.Symlink(raceOutsideTarget, raceOutside); err != nil {
		t.Fatal(err)
	}
	_, err = dest2.write(Manifest{})
	f = nil
	if !errors.As(err, &f) || f.Code != fault.Conflict || f.Details["reason"] != "exists" {
		t.Errorf("write after planting outside symlink: %v, want conflict exists", err)
	}
	if _, err := os.Lstat(raceOutsideTarget); !os.IsNotExist(err) {
		t.Errorf("wrote through planted outside symlink: %v", err)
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

// Searchable-only (0100) ancestors and unsearchable (0000) targets must
// classify cleanly without surfacing raw EACCES: targets inside state still
// return failed_precondition (inside_state_dir), targets outside state still
// return conflict (exists), and symlink hops through state that escape via ..
// preserve their trailing suffix.
func TestExportClassifiesSymlinksAcrossSearchOnlyAncestors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits are bypassed when running as root")
	}
	base := t.TempDir()
	state := filepath.Join(base, "state")
	stateSearch := filepath.Join(state, "search")
	stateSearchChild := filepath.Join(stateSearch, "child")
	stateNoAccess := filepath.Join(state, "noaccess")
	outsideSearch := filepath.Join(base, "outside-search")
	outsideSearchChild := filepath.Join(outsideSearch, "child")
	outsideNoAccess := filepath.Join(base, "outside-noaccess")
	for _, p := range []string{
		filepath.Join(state, "logs"),
		stateSearchChild,
		stateNoAccess,
		outsideSearchChild,
		outsideNoAccess,
	} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d := openDir(t, filepath.Join(state, "logs"))

	outsideFile := filepath.Join(outsideSearch, "file.txt")
	if err := os.WriteFile(outsideFile, []byte("keep-outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(stateSearch, "secret.log")
	if err := os.WriteFile(stateFile, []byte("keep-state"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create symlinks before restricting directory permissions.
	inSearchChildLink := filepath.Join(base, "in-search-child")
	outSearchChildLink := filepath.Join(base, "out-search-child")
	inNoAccessLink := filepath.Join(base, "in-noaccess")
	outNoAccessLink := filepath.Join(base, "out-noaccess")
	hopIntoState := filepath.Join(base, "hop-state")
	escapeThroughHop := filepath.Join(base, "escape-through-hop")
	hopIntoOutside := filepath.Join(base, "hop-outside")
	enterThroughHop := filepath.Join(base, "enter-through-hop")
	brokenEscape := filepath.Join(base, "broken-escape")
	for _, link := range [][2]string{
		{stateSearchChild, inSearchChildLink},
		{outsideSearchChild, outSearchChildLink},
		{stateNoAccess, inNoAccessLink},
		{outsideNoAccess, outNoAccessLink},
		{stateSearch, hopIntoState},
		{"hop-state/../../outside-search/file.txt", escapeThroughHop},
		{outsideSearch, hopIntoOutside},
		{"hop-outside/../state/search/secret.log", enterThroughHop},
		{state + "/missing/../../outside-search/file.txt", brokenEscape},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}

	for _, dir := range []string{stateSearch, outsideSearch} {
		dir := dir
		if err := os.Chmod(dir, 0o100); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	for _, dir := range []string{stateNoAccess, outsideNoAccess} {
		dir := dir
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}

	for _, out := range []string{inSearchChildLink, inNoAccessLink, enterThroughHop} {
		for _, dry := range []bool{true, false} {
			_, err := Export(ExportRequest{Logs: d, StateHome: state, Out: out, DryRun: dry})
			var f *fault.Error
			if !errors.As(err, &f) || f.Code != fault.FailedPrecondition || f.Details["reason"] != "inside_state_dir" {
				t.Errorf("--out %s (dry %v): %v, want failed_precondition inside_state_dir", out, dry, err)
			}
		}
	}
	for _, out := range []string{outSearchChildLink, outNoAccessLink, escapeThroughHop, brokenEscape} {
		for _, dry := range []bool{true, false} {
			_, err := Export(ExportRequest{Logs: d, StateHome: state, Out: out, DryRun: dry})
			var f *fault.Error
			if !errors.As(err, &f) || f.Code != fault.Conflict || f.Details["reason"] != "exists" {
				t.Errorf("--out %s (dry %v): %v, want conflict exists", out, dry, err)
			}
		}
	}
	// A real export into a writable directory under a search-only outside ancestor still succeeds.
	okOut := filepath.Join(outsideSearchChild, "ok.tar.gz")
	if res, err := Export(ExportRequest{Logs: d, StateHome: state, Out: okOut}); err != nil || !res.Written {
		t.Fatalf("export under search-only outside ancestor: %+v %v", res, err)
	}
	if b, err := os.ReadFile(outsideFile); err != nil || string(b) != "keep-outside" {
		t.Errorf("outsideFile modified: %q %v", b, err)
	}
	if b, err := os.ReadFile(stateFile); err != nil || string(b) != "keep-state" {
		t.Errorf("stateFile modified: %q %v", b, err)
	}
}

// The post-write check (checkDir) rechecks only the held directory's ancestry,
// not the current basename: if another actor replaces the basename with a
// symlink into state after the file was created, checkDir stays clean (and
// does not remove the replacement link), while moving the directory into state
// is still caught.
func TestDestinationCheckDirIgnoresReplacedBasename(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	outside := filepath.Join(base, "outside")
	for _, p := range []string{filepath.Join(state, "logs"), outside} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bundle := filepath.Join(outside, "bundle.tar.gz")
	dest, err := openOut(bundle, state)
	if err != nil {
		t.Fatal(err)
	}
	defer dest.close()

	// Simulate another actor replacing the basename with a symlink to state.
	if err := os.Symlink(state, bundle); err != nil {
		t.Fatal(err)
	}
	if err := dest.checkDir(); err != nil {
		t.Errorf("checkDir with replaced basename: %v, want nil", err)
	}
	var f *fault.Error
	if err := dest.check(); !errors.As(err, &f) || f.Code != fault.FailedPrecondition || f.Details["reason"] != "inside_state_dir" {
		t.Errorf("check with replaced basename: %v, want failed_precondition inside_state_dir", err)
	}
	// Moving the held directory itself into state is still caught by checkDir.
	moved := filepath.Join(state, "logs", "moved")
	if err := os.Rename(outside, moved); err != nil {
		t.Fatal(err)
	}
	f = nil
	if err := dest.checkDir(); !errors.As(err, &f) || f.Code != fault.FailedPrecondition || f.Details["reason"] != "inside_state_dir" {
		t.Errorf("checkDir after moving directory into state: %v, want failed_precondition inside_state_dir", err)
	}
}
