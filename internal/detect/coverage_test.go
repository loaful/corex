package detect

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// manifestFixture is one entry of testdata/fixtures.toml.
type manifestFixture struct {
	Harness    string            `toml:"harness"`
	State      string            `toml:"state"`
	VT         string            `toml:"vt"`
	Provenance string            `toml:"provenance"`
	Note       string            `toml:"note"`
	Status     map[string]string `toml:"status"`
	Expect     map[string]string `toml:"expect"`
}

func readManifest(t testing.TB, path string) []manifestFixture {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Fixture []manifestFixture `toml:"fixture"`
	}
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m.Fixture
}

// coverageGaps lists what breaks the coverage contract: a declared state
// with no fixture, a fixture of an undeclared state, a fixture with no file
// or no provenance, and an unsupported state that has a fixture anyway.
func coverageGaps(states map[string][]StateDecl, fixtures []manifestFixture, exists func(string) bool) []string {
	var gaps []string
	covered := map[string]bool{}
	for _, f := range fixtures {
		key := f.Harness + "/" + f.State
		covered[key] = true
		declared := false
		for _, s := range states[f.Harness] {
			if s.Name == f.State {
				declared = true
				if s.Unsupported != "" {
					gaps = append(gaps, key+": declared unsupported, yet has a fixture")
				}
			}
		}
		if !declared {
			gaps = append(gaps, key+": a fixture of a state its profile does not declare")
		}
		if f.Provenance != "rex-captured" && f.Provenance != "synthetic" {
			gaps = append(gaps, fmt.Sprintf("%s: provenance %q, want rex-captured or synthetic", key, f.Provenance))
		}
		if f.VT != "" && !exists(f.VT) {
			gaps = append(gaps, key+": fixture file "+f.VT+" is missing")
		}
	}
	for h, decl := range states {
		for _, s := range decl {
			if s.Unsupported == "" && !covered[h+"/"+s.Name] {
				gaps = append(gaps, h+"/"+s.Name+": declared, with no fixture")
			}
		}
	}
	slices.Sort(gaps)
	return gaps
}

func TestEveryDeclaredStateHasItsFixture(t *testing.T) {
	states, err := States()
	if err != nil {
		t.Fatal(err)
	}
	fixtures := readManifest(t, filepath.Join("testdata", "fixtures.toml"))
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join("testdata", name))
		return err == nil
	}
	for _, gap := range coverageGaps(states, fixtures, exists) {
		t.Error(gap)
	}
	// The gate fails when a fixture goes missing, or a state loses its
	// entries (a state may have several).
	first := fixtures[0]
	dropped := slices.DeleteFunc(slices.Clone(fixtures), func(f manifestFixture) bool {
		return f.Harness == first.Harness && f.State == first.State
	})
	if gaps := coverageGaps(states, dropped, exists); len(gaps) != 1 || !strings.Contains(gaps[0], "declared, with no fixture") {
		t.Errorf("a dropped entry: %v", gaps)
	}
	if gaps := coverageGaps(states, fixtures, func(string) bool { return false }); len(gaps) == 0 {
		t.Error("missing files went unnoticed")
	}
	for _, h := range supported {
		if len(states[h]) == 0 {
			t.Errorf("%s declares no states", h)
		}
	}
}

func TestEachFixtureGetsTheVerdictItClaims(t *testing.T) {
	for _, f := range readManifest(t, filepath.Join("testdata", "fixtures.toml")) {
		in := Input{Status: Status{State: f.Status["state"], Kind: f.Status["kind"], Msg: f.Status["msg"], App: f.Status["app"]}}
		if f.VT != "" {
			in.Captured, in.VT = true, fixture(t, strings.TrimSuffix(f.VT, ".ansi"))
		}
		v, err := Evaluate(f.Harness, in)
		if err != nil {
			t.Fatal(err)
		}
		dialog := string(v.Dialog.Kind)
		if v.Dialog.Trust != "" {
			dialog += ":" + v.Dialog.Trust
		}
		got := map[string]string{"box": v.Box.String(), "dialog": dialog, "override": string(v.Override), "blocker": string(v.Blocker), "rule": v.RuleID, "background_work": map[bool]string{true: "true"}[v.BackgroundWork]}
		for k, have := range got {
			if f.Expect[k] != have {
				t.Errorf("%s/%s (%s): %s %q, want %q", f.Harness, f.State, f.VT, k, have, f.Expect[k])
			}
		}
	}
}
