package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// A session or block value is a full id, a unique prefix of one (with or
// without its scheme), or a name; anything that could be a path, a query,
// an escape, or two words is refused before any I/O.
func TestSessionAndBlockRefsAreLexical(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		v    string
		ok   bool
	}{
		{KindSessionID, "session:01a28ae0-9008-7fe3-b4a9-859619a0f489", true},
		{KindSessionID, "session:01a28ae0", true},
		{KindSessionID, "01a28ae0-90", true},
		{KindSessionID, "corex-owl-31", true},
		{KindSessionID, "Login_Fix.2", true},
		{KindBlockID, "block:01a28ae6", true},
		{KindBlockID, "login-design", true},
		{KindSessionID, "session:XYZ", false},
		{KindSessionID, "session:", false},
		{KindSessionID, "block:01a28ae6", false},
		{KindBlockID, "session:01a28ae6", false},
		{KindSessionID, "two words", false},
		{KindSessionID, "../../etc/passwd", false},
		{KindSessionID, "a/b", false},
		{KindSessionID, "-x", false},
		{KindSessionID, ".hidden", false},
		{KindSessionID, "res_123?fields=secret", false},
		{KindSessionID, "zero\u200bwidth", false},
		{KindSessionID, strings.Repeat("a", 65), false},
	} {
		_, err := (Value{Kind: c.kind}).check(c.v)
		if (err == nil) != c.ok {
			t.Errorf("%s %q: err %v, want ok=%v", c.kind, c.v, err, c.ok)
		}
	}
	if p, ok := UUIDPrefix(KindSessionID, "session:01a28ae0"); !ok || p != "01a28ae0" {
		t.Errorf("UUIDPrefix = %q, %v", p, ok)
	}
	if _, ok := UUIDPrefix(KindSessionID, "corex-owl-31"); ok {
		t.Error("a name is taken for a uuid prefix")
	}
}

// The registry resolves every reference after the guard and --input and
// before the command, which sees only full ids; a full id is never sent to
// the resolver, and without one a reference is invalid_input.
func TestRegistryResolvesRefsBeforeTheCommand(t *testing.T) {
	const full = "session:01a28ae0-9008-7fe3-b4a9-859619a0f489"
	var seen []string
	var resolved []string
	guarded := false
	r := &Registry{
		Groups: []Group{{Path: []string{"epic"}, Summary: "Epics"}},
		Commands: []*Command{{
			Path: []string{"epic", "show"}, Summary: "show", Tier: TierRead, Input: true, Guard: GuardHuman,
			Args:     []Arg{{Name: "session", Value: Value{Kind: KindSessionID}}},
			Flags:    []Flag{{Name: "block", Repeat: true, Value: Value{Kind: KindBlockID}}},
			Examples: []string{"a", "b"},
			Run: func(c *Ctx, in Input) (Result, error) {
				seen = append(append(seen, in.Arg("session")), in.All("block")...)
				return Result{Data: map[string]any{}}, nil
			},
		}},
		HumanGate: func(func(string) string) error { guarded = true; return nil },
		Resolve: func(c *Ctx, kind Kind, ref string) (string, error) {
			if !guarded {
				t.Error("resolved before the guard ran")
			}
			resolved = append(resolved, ref)
			switch {
			case ref == "corex-owl-31" && kind == KindSessionID:
				return full, nil
			case ref == "tab" && kind == KindBlockID:
				return "block:01a28ae6-3c50-752f-8d65-51cea5a2fb6d", nil
			case ref == "dup":
				return "", fault.New(fault.Conflict, "ambiguous").With("reason", "ambiguous_ref")
			case ref == "liar":
				return "corex-owl-31", nil
			}
			return "", fault.New(fault.NotFound, "no such")
		},
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string) {
		var o, e bytes.Buffer
		p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Machine}
		code := r.Execute(&Ctx{Context: context.Background(), Getenv: func(string) string { return "" }, Out: p}, args)
		var env struct {
			Error *struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(o.Bytes(), &env)
		if env.Error != nil {
			return code, env.Error.Code
		}
		return code, ""
	}
	if code, ec := run("epic", "show", "corex-owl-31", "--block", "tab", "--block", "block:01a28ae6-3c99-7000-8000-000000000002"); code != 0 || ec != "" {
		t.Fatalf("exit %d %s", code, ec)
	}
	if want := []string{full, "block:01a28ae6-3c50-752f-8d65-51cea5a2fb6d", "block:01a28ae6-3c99-7000-8000-000000000002"}; strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("the command saw %q, want %q", seen, want)
	}
	if strings.Join(resolved, ",") != "corex-owl-31,tab" {
		t.Errorf("resolved %q: a full id went to the resolver", resolved)
	}
	seen, resolved = nil, nil
	if code, ec := run("epic", "show", "--input", `{"session":"corex-owl-31"}`); code != 0 || ec != "" || len(seen) != 1 || seen[0] != full {
		t.Errorf("--input: exit %d %s, saw %q", code, ec, seen)
	}
	seen = nil
	for _, c := range []struct {
		ref, code string
		exit      int
	}{{"dup", "conflict", 5}, {"nonesuch", "not_found", 4}, {"liar", "internal", 1}} {
		if code, ec := run("epic", "show", c.ref); code != c.exit || ec != c.code {
			t.Errorf("%s: exit %d %s, want %d %s", c.ref, code, ec, c.exit, c.code)
		}
	}
	if len(seen) != 0 {
		t.Errorf("a failed resolution ran the command: %q", seen)
	}
	r.Resolve = nil
	if code, ec := run("epic", "show", "corex-owl-31"); code != 2 || ec != "invalid_input" {
		t.Errorf("no resolver: exit %d %s, want 2 invalid_input", code, ec)
	}
	if code, ec := run("epic", "show", full); code != 0 || ec != "" {
		t.Errorf("a full id with no resolver: exit %d %s", code, ec)
	}
}
