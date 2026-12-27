package core

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The kind inventory (Kinds) is what ParseKind accepts: each kind parses as
// itself and names its handles, and nothing else parses.
func TestKindInventoryParses(t *testing.T) {
	if len(Kinds()) == 0 {
		t.Fatal("an empty kind inventory")
	}
	for _, k := range Kinds() {
		if got, err := ParseKind(string(k)); err != nil || got != k {
			t.Errorf("ParseKind(%q) = %q, %v", k, got, err)
		}
		if got := KindOf(NameHandle(k, nil)); got != k {
			t.Errorf("KindOf(%s handle) = %q", k, got)
		}
	}
	for _, s := range []string{"", "bogus", "Claude", "shell"} {
		if k, err := ParseKind(s); err == nil {
			t.Errorf("ParseKind(%q) = %q, want refused", s, k)
		}
	}
}

// launchFlags are the model and effort flags each kind's CLI starts with for
// model m-1 at effort high, from each CLI's --help.
var launchFlags = map[Kind][]string{
	Claude: {"--model", "m-1", "--effort", "high"},
	Agy:    {"--model", "m-1", "--effort", "high"},
	Codex:  {"-m", "m-1", "-c", "model_reasoning_effort=high"},
	Pi:     {"--model", "m-1", "--thinking", "high"},
}

// The launch contracts core owns supply every kind of the inventory: the
// efforts its CLI takes and the model and effort flags it starts with. The
// per-kind facts that are documented as absent stay so: a model family of
// its own (Pi runs whatever its user configured), in-process delivery (Pi
// only), and the turn-end notification (Claude Code and Codex only). A kind
// outside the inventory takes no effort.
func TestKindInventoryCoreContracts(t *testing.T) {
	noFamily := []Kind{Pi}
	inProcess := []Kind{Pi}
	notifies := []Kind{Claude, Codex}
	for _, k := range Kinds() {
		if _, err := ParseLaunch(k, "m-1", "low"); err != nil {
			t.Errorf("%s: %v", k, err)
		}
		want, ok := launchFlags[k]
		if !ok {
			t.Errorf("%s: no expected launch flags", k)
		}
		if args := (Launch{Model: "m-1", Effort: "high"}).Args(k, []string{string(k), "--", "brief"}); !slices.Equal(args, append(append([]string{string(k)}, want...), "--", "brief")) {
			t.Errorf("%s: launch flags %q, want %q", k, args, want)
		}
		if f := Family(k, ""); (f == "") != slices.Contains(noFamily, k) {
			t.Errorf("%s: family %q", k, f)
		}
		if k.InProcess() != slices.Contains(inProcess, k) || k.Notifies() != slices.Contains(notifies, k) {
			t.Errorf("%s: in-process %v notifies %v", k, k.InProcess(), k.Notifies())
		}
	}
	if _, err := ParseLaunch("bogus", "", "low"); err == nil {
		t.Error("an unknown kind took an effort")
	}
}

// sources is where declaredConsts parses, and what it imports with. They are
// shared: an importer keeps what it has type-checked, and the standard library
// takes seconds.
var sources = sync.OnceValues(func() (*token.FileSet, types.Importer) {
	fset := token.NewFileSet()
	return fset, importer.ForCompiler(fset, "source", nil)
})

// declaredConsts are the values of the string constants of type typ the
// package declares, whatever their spelling: its non-test files, plus extra
// sources, type-checked, with every package-level constant of that type read
// from the type scope.
func declaredConsts(t testing.TB, typ string, extra ...string) []string {
	t.Helper()
	fset, imports := sources()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var parsed []*ast.File
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		pf, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, pf)
	}
	for i, src := range extra {
		pf, err := parser.ParseFile(fset, fmt.Sprintf("extra%d.go", i), src, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, pf)
	}
	conf := types.Config{Importer: imports}
	pkg, err := conf.Check("github.com/loaful/corex/internal/core", fset, parsed, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := pkg.Scope().Lookup(typ).Type()
	var out []string
	for _, name := range pkg.Scope().Names() {
		if c, ok := pkg.Scope().Lookup(name).(*types.Const); ok && types.Identical(c.Type(), want) {
			out = append(out, constant.StringVal(c.Val()))
		}
	}
	return out
}

// declaredKinds are the Kind constants the package declares.
func declaredKinds(t testing.TB, extra ...string) []Kind {
	t.Helper()
	var out []Kind
	for _, v := range declaredConsts(t, "Kind", extra...) {
		out = append(out, Kind(v))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Kinds lists exactly the Kind constants the package declares, read from its
// type-checked source apart from the list, so a declared harness cannot be
// left out of the inventory and every contract test over it; the check fails
// on a declared kind the list omits, however it is spelled.
func TestKindsListsEveryDeclaredKind(t *testing.T) {
	listed := Kinds()
	slices.Sort(listed)
	if declared := declaredKinds(t); len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Errorf("declared kinds %q, Kinds() %q", declared, listed)
	}
	for _, decl := range []string{
		`const Gemini Kind = "gemini"`,
		`const Gemini = Kind("gemini")`,
		`const Gemini Kind = "gem" + "ini"`,
	} {
		if declared := declaredKinds(t, "package core\n\n"+decl+"\n"); slices.Equal(declared, listed) || !slices.Contains(declared, Kind("gemini")) {
			t.Errorf("%s: a declared kind missing from Kinds() passed: %q", decl, declared)
		}
	}
}
