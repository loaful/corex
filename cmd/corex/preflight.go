package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// preflightTimeout bounds each probe's subprocess.
const preflightTimeout = 2 * time.Second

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
	pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	switch err := p.rexServer(pctx, bin); {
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
	pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	v, err := p.amqVersion(pctx, bin)
	switch {
	case err == nil:
		c.Status, c.Summary = "ok", fmt.Sprintf("%s %s (needs >= %s)", bin, v, amq.MinVersion)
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
		c.Fix = "run `corex install setup` to stamp it; state an earlier version wrote goes first (README, Upgrading)"
	default:
		found := "a stamp that does not decode"
		if st.Version != 0 {
			found = fmt.Sprintf("state version %d", st.Version)
		}
		c.Status, c.Summary = "fail", fmt.Sprintf("%s holds %s; this binary writes version %d", paths.Home, found, st.Want)
		c.Fix = fmt.Sprintf("stop the agents and their amq wake processes, remove %s, then run `corex install setup` (README, Upgrading)", paths.Home)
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
	if legacy := gate.LegacyPending(); legacy != "" {
		c.Status, c.Summary = "warn", fmt.Sprintf("the folder-trust book an earlier version kept at %s is not yet moved to %s", legacy, book)
		c.Fix = "run `corex install setup` before you remove the state directory"
		return c
	}
	c.Status, c.Summary = "ok", "book "+book
	return c
}

// setupState is install setup's part in the adapter's own directories: it
// moves a folder-trust book an earlier version left in the state directory
// to the config directory, then stamps the state directory with the version
// this binary writes. A failure is a note: the files setup wrote stay
// reported.
func setupState(ctx context.Context, paths store.Paths, gate trust.Gate, dryRun bool) []string {
	var notes []string
	legacy := gate.LegacyPending()
	book := filepath.Join(gate.Config, "trust.json")
	if dryRun {
		if legacy != "" {
			notes = append(notes, fmt.Sprintf("Would move the folder-trust book from %s to %s.", legacy, book))
		}
		return notes
	}
	switch did, err := gate.MigrateLegacy(ctx); {
	case err != nil:
		notes = append(notes, fmt.Sprintf("The folder-trust book at %s was not moved: %v", legacy, err))
	case did == trust.LegacyMoved:
		notes = append(notes, fmt.Sprintf("Moved the folder-trust book from %s to %s.", legacy, book))
	case did == trust.LegacySuperseded:
		notes = append(notes, fmt.Sprintf("Removed %s: the folder-trust book at %s supersedes it.", legacy, book))
	}
	switch st, err := paths.StampState(); {
	case err != nil:
		notes = append(notes, fmt.Sprintf("The state directory %s was not stamped: %v", paths.Home, err))
	case st.Status == store.StampOther:
		notes = append(notes, fmt.Sprintf("%s holds state another version wrote (%s): stop the agents and their amq wake processes, remove it, and run setup again (README, Upgrading).", paths.Home, filepath.Base(st.Path)))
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
