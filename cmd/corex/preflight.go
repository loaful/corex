package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// preflightTimeout bounds each probe: status reports what did not answer
// by then and goes on (bounded).
var preflightTimeout = 2 * time.Second

// bounded runs probe under preflightTimeout and returns once it answers or
// the budget runs out, whichever comes first. A cancelled subprocess can
// outlive its budget (a wrapper whose child holds its output open is waited
// for until that closes, plus Rex's WaitDelay); status does not wait for it,
// and the process exits soon after.
func bounded[T any](ctx context.Context, probe func(context.Context) (T, error)) (T, error) {
	budget := preflightTimeout
	pctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	type answer struct {
		v   T
		err error
	}
	done := make(chan answer, 1)
	go func() {
		v, err := probe(pctx)
		done <- answer{v, err}
	}()
	select {
	case a := <-done:
		return a.v, a.err
	case <-pctx.Done():
		select {
		case a := <-done: // it answered as the time ran out
			return a.v, a.err
		default:
			var zero T
			return zero, fmt.Errorf("no answer within %s: %w", budget, pctx.Err())
		}
	}
}

// runtimeCheck is one row of install status's runtime checks: what the
// hooks need besides the installed files.
type runtimeCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // ok, warn, or fail
	Summary string `json:"summary"`
	Fix     string `json:"fix,omitempty"`
}

// runtimeProbes are the read-only system calls behind the checks; tests replace them.
type runtimeProbes struct {
	rexBin     func() (string, error)
	rexServer  func(ctx context.Context, bin string) error
	amqBin     func() (string, error)
	amqVersion func(ctx context.Context, bin string) (string, error)
}

func systemProbes() runtimeProbes {
	return runtimeProbes{
		rexBin: rex.ResolveBin,
		rexServer: func(ctx context.Context, bin string) error {
			_, err := rex.Client{Bin: bin}.Whoami(ctx)
			return err
		},
		amqBin:     amq.ResolveBin,
		amqVersion: amq.Version,
	}
}

// runtimeChecks are install status's checks, in order: rex, amq, the state
// directory's stamp, and the folder-trust book.
func runtimeChecks(ctx context.Context, p runtimeProbes, paths store.Paths, gate trust.Gate) []runtimeCheck {
	return []runtimeCheck{rexCheck(ctx, p), amqCheck(ctx, p), stateCheck(paths), trustBookCheck(gate)}
}

func rexCheck(ctx context.Context, p runtimeProbes) runtimeCheck {
	c := runtimeCheck{Name: "rex"}
	bin, err := p.rexBin()
	if err != nil {
		c.Status, c.Summary, c.Fix = "fail", "no rex binary: "+err.Error(), "install Rex, or set COREX_REX to its binary"
		return c
	}
	_, err = bounded(ctx, func(ctx context.Context) (struct{}, error) { return struct{}{}, p.rexServer(ctx, bin) })
	switch {
	case err == nil:
		c.Status, c.Summary = "ok", bin+" (server reachable)"
	case errors.Is(err, rex.ErrNoBinary):
		c.Status, c.Summary, c.Fix = "fail", bin+" cannot run: "+err.Error(), "reinstall Rex, or set COREX_REX to its binary"
	default:
		c.Status, c.Summary, c.Fix = "warn", bin+" (server not reachable: "+err.Error()+")", "open Rex and start agents in a Rex terminal"
	}
	return c
}

func amqCheck(ctx context.Context, p runtimeProbes) runtimeCheck {
	c := runtimeCheck{Name: "amq"}
	bin, err := p.amqBin()
	if err != nil {
		c.Status, c.Summary, c.Fix = "fail", "no amq binary: "+err.Error(), "brew install est7/tap/corex (it pulls in amq), or set COREX_AMQ"
		return c
	}
	v, err := bounded(ctx, func(ctx context.Context) (string, error) { return p.amqVersion(ctx, bin) })
	switch {
	case err == nil && amq.NewerThanTested(v):
		c.Status = "warn"
		c.Summary = fmt.Sprintf("%s %s is newer than tested %s (needs >= %s)", bin, v, amq.TestedVersion, amq.MinVersion)
		c.Fix = "review amq changelog and run `COREX_REAL=1 go test ./...`"
	case err == nil:
		c.Status, c.Summary = "ok", fmt.Sprintf("%s %s (needs >= %s, tested <= %s)", bin, v, amq.MinVersion, amq.TestedVersion)
	case errors.Is(err, amq.ErrAmqTooOld):
		c.Status, c.Summary, c.Fix = "fail", fmt.Sprintf("%s %s is older than %s", bin, v, amq.MinVersion), "brew update && brew upgrade amq"
	default:
		c.Status, c.Summary, c.Fix = "warn", fmt.Sprintf("%s: version not known (%v)", bin, err), "run `amq --version`; corex needs amq >= "+amq.MinVersion
	}
	return c
}

func stateCheck(paths store.Paths) runtimeCheck {
	c := runtimeCheck{Name: "state"}
	st, err := paths.ReadStateStamp()
	if err != nil {
		c.Status, c.Summary = "warn", fmt.Sprintf("%s: %v", paths.Home, err)
		return c
	}
	switch st.Status {
	case store.StampCurrent:
		c.Status, c.Summary = "ok", fmt.Sprintf("%s (state version %d)", paths.Home, st.Version)
	case store.StampAbsent:
		c.Status, c.Summary = "ok", paths.Home+" (no state yet)"
	case store.StampUnstamped:
		c.Status, c.Summary = "warn", fmt.Sprintf("%s has no version stamp (%s)", paths.Home, filepath.Base(st.Path))
		c.Fix = "run `corex install setup` to stamp it in place (README, Upgrading)"
	case store.StampOlder:
		c.Status, c.Summary = "warn", fmt.Sprintf("%s holds state version %d; this binary writes version %d", paths.Home, st.Version, st.Want)
		c.Fix = "run `corex install setup`: it migrates the state in place and keeps unread mail (README, Upgrading)"
	case store.StampNewer:
		c.Status, c.Summary = "fail", fmt.Sprintf("%s holds state version %d, which a later corex wrote; this binary writes version %d", paths.Home, st.Version, st.Want)
		c.Fix = "run that corex or a later one: this one leaves the state as it is"
	default:
		c.Status, c.Summary = "fail", fmt.Sprintf("%s holds a stamp that does not decode; this binary writes version %d", paths.Home, st.Want)
		c.Fix = fmt.Sprintf("restore %s, or remove it if the state under it is this version's, then run `corex install setup`", st.Path)
	}
	return c
}

func trustBookCheck(gate trust.Gate) runtimeCheck {
	c := runtimeCheck{Name: "trust"}
	if gate.Config == "" {
		c.Status, c.Summary, c.Fix = "fail", "no config directory, so folder trust cannot be recorded", "set HOME or XDG_CONFIG_HOME"
		return c
	}
	book := filepath.Join(gate.Config, "trust.json")
	legacy, err := gate.LegacyPending()
	if err != nil {
		c.Status, c.Summary, c.Fix = "fail", err.Error(), "repair what it names, then run `corex install setup`; keep the state directory until this check is ok"
		return c
	}
	if _, err := gate.Roots(); err != nil {
		c.Status, c.Summary, c.Fix = "fail", err.Error(), "repair or remove "+book+" (folder trust is then granted again with `corex trust grant`)"
		return c
	}
	if legacy != "" {
		c.Status, c.Summary = "warn", fmt.Sprintf("the folder-trust book an earlier version kept at %s is not yet moved to %s", legacy, book)
		c.Fix = "run `corex install setup`, and remove the state directory only once this check is ok"
		return c
	}
	if dirWithin(gate.Config, gate.State) {
		c.Status, c.Summary = "warn", fmt.Sprintf("the folder-trust book %s lives in the state directory %s: removing that directory removes the book", book, gate.State)
		c.Fix = "point XDG_CONFIG_HOME or COREX_HOME elsewhere so the config and state directories are apart"
		return c
	}
	c.Status, c.Summary = "ok", "book "+book
	return c
}

// dirWithin reports whether dir is base or inside it, both resolved through
// symbolic links; false when either cannot be resolved.
func dirWithin(dir, base string) bool {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	b, err := filepath.EvalSymlinks(base)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(b, d)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// setupState is install setup's part in the adapter's own directories: it
// moves a folder-trust book an earlier version left in the state directory
// to the config directory, migrates the state directory in place to the
// version this binary writes (store.Paths.MigrateState: the AMQ root and
// its unread mail stay), records the digest of each hook set setup made
// current (hooks, install.HookDigests) for SessionStart's version guard,
// and brings every waker under the AMQ root to its lease (sweep), so one
// an earlier version left behind is replaced or retired. A failure is a
// note: the files setup wrote stay reported.
func setupState(ctx context.Context, paths store.Paths, gate trust.Gate, dryRun bool, hooks map[string]string, sweep func(context.Context) (app.WakerSweep, error)) []string {
	var notes []string
	// State this binary cannot migrate is refused before anything in it
	// changes, the trust book's move included.
	switch st, err := paths.ReadStateStamp(); {
	case err != nil:
		return []string{fmt.Sprintf("The state directory %s was not read, and nothing in it was changed: %v.", paths.Home, err)}
	case st.Status == store.StampNewer:
		return []string{fmt.Sprintf("The state directory %s holds version %d, which a later corex wrote; nothing in it was changed: run that corex or a later one.", paths.Home, st.Version)}
	case st.Status == store.StampOther:
		return []string{fmt.Sprintf("%s does not decode as a state stamp; nothing in the state directory was changed: restore it, or remove it if the state under it is this version's.", st.Path)}
	}
	legacy, _ := gate.LegacyPending() // MigrateLegacy and PreviewLegacy report a failure
	book := filepath.Join(gate.Config, "trust.json")
	if dryRun {
		switch did, err := gate.PreviewLegacy(); {
		case err != nil:
			notes = append(notes, fmt.Sprintf("Would not move the folder-trust book, and would remove nothing: %v.", err))
		case did == trust.LegacyMoved:
			notes = append(notes, fmt.Sprintf("Would move the folder-trust book from %s to %s.", legacy, book))
		case did == trust.LegacySuperseded:
			notes = append(notes, fmt.Sprintf("Would remove %s: the folder-trust book at %s supersedes it.", legacy, book))
		}
		if st, err := paths.ReadStateStamp(); err == nil && (st.Status == store.StampOlder || st.Status == store.StampUnstamped) {
			notes = append(notes, fmt.Sprintf("Would migrate the state directory %s in place to version %d, keeping its mail.", paths.Home, st.Want))
		}
		return notes
	}
	switch did, err := gate.MigrateLegacy(ctx); {
	case err != nil:
		notes = append(notes, fmt.Sprintf("The folder-trust book was not moved, and nothing was removed: %v. Keep the state directory until `corex install status` reports trust ok.", err))
	case did == trust.LegacyMoved:
		notes = append(notes, fmt.Sprintf("Moved the folder-trust book from %s to %s.", legacy, book))
	case did == trust.LegacySuperseded:
		notes = append(notes, fmt.Sprintf("Removed %s: the folder-trust book at %s supersedes it.", legacy, book))
	}
	st, applied, err := paths.MigrateState(ctx)
	for _, step := range applied {
		notes = append(notes, fmt.Sprintf("Migrated the state directory %s: %s.", paths.Home, step))
	}
	if err != nil {
		return append(notes, fmt.Sprintf("The state directory was not brought to version %d, and nothing in it was removed: %v.", st.Want, err))
	}
	if len(hooks) > 0 {
		if err := paths.StampHooks(ctx, hooks); err != nil {
			notes = append(notes, fmt.Sprintf("The installed hook versions were not recorded (SessionStart will ask for setup again): %v", err))
		}
	}
	if sweep == nil {
		return notes
	}
	sw, err := sweep(ctx)
	if err != nil {
		return append(notes, fmt.Sprintf("The wakers under %s were not swept: %v", paths.Root(), err))
	}
	if n := len(sw.Replaced) + len(sw.Retired); n > 0 {
		notes = append(notes, fmt.Sprintf("Brought %d waker(s) to their agents' leases: replaced %v, retired %v (mail untouched).", n, sw.Replaced, sw.Retired))
	}
	for h, why := range sw.Failed {
		notes = append(notes, fmt.Sprintf("The waker of %s was not settled (its next hook tries again): %s", h, why))
	}
	return notes
}

// legacyDirNotes names the pre-rename rex-amq-adapter directories still on
// disk. The adapter reads neither (README, Upgrading); moving what the user
// wants to keep is theirs to do.
func legacyDirNotes(getenv func(string) string, config string) []string {
	var notes []string
	home := getenv("HOME")
	if base := getenv("XDG_CONFIG_HOME"); base != "" || home != "" {
		if base == "" {
			base = filepath.Join(home, ".config")
		}
		if dir := filepath.Join(base, "rex-amq-adapter"); isDir(dir) {
			notes = append(notes, fmt.Sprintf("The pre-rename config directory %s is still there and is not read: move config.toml (hub_dirs) and crews/routing.toml into %s if you want them, then remove it.", dir, config))
		}
	}
	if home != "" {
		if dir := filepath.Join(home, ".local", "state", "rex-amq-adapter"); isDir(dir) {
			notes = append(notes, fmt.Sprintf("The pre-rename state directory %s is still there and is not read: stop any amq wake processes that use it, then remove it.", dir))
		}
	}
	return notes
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
