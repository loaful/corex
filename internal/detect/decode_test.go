package detect

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestTheDecoderIsBoundedAndNotATerminalEmulator(t *testing.T) {
	for name, tc := range map[string]struct{ vt, want string }{
		"OSC 8 keeps the display text":  {"see \x1b]8;;https://x.test\x07the docs\x1b]8;;\x07 now", "see the docs now"},
		"OSC ended by ST":               {"a\x1b]0;title\x1b\\b", "ab"},
		"DCS, PM and APC are consumed":  {"a\x1bPdata\x1b\\b\x1b^pm\x1b\\c\x1b_apc\x1b\\d", "abcd"},
		"an nF escape leaves no text":   {"\x1b(Bplain", "plain"},
		"CUF draws spaces":              {"a\x1b[3Cb", "a b"},
		"EL erases to the row's end":    {"abcdef\x1b[3D\x1b[Kx\rab\x1b[K", "ab"},
		"EL 2 clears the row in place":  {"junk\x1b[2Kok", " ok"},
		"bare CR overwrites, not erase": {"hello\rJ", "Jello"},
		"tab advances":                  {"a\tb", "a b"},
		"unterminated OSC is consumed":  {"a\x1b]8;;never ends", "a"},
	} {
		if got := PlainText(tc.vt); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	// Colon and semicolon SGR forms colour a cell the same.
	for _, vt := range []string{"\x1b[38;5;8mx", "\x1b[38:5:8mx", "\x1b[2;38:5:8mx"} {
		if c := decode(vt)[0][0]; c.fg.String() != "5;8" {
			t.Errorf("%q: fg %q, want 5;8", vt, c.fg.String())
		}
	}
	for _, vt := range []string{"\x1b[38;2;1;2;3mx", "\x1b[38:2::1:2:3mx", "\x1b[38:2:1:2:3mx"} {
		if c := decode(vt)[0][0]; c.fg.String() != "2;1;2;3" {
			t.Errorf("%q: fg %q, want 2;1;2;3", vt, c.fg.String())
		}
	}
	// Bounds: a huge forward move and an unterminated string stay cheap.
	if got := decode("\x1b[999999999Cx"); len(got[0]) > maxColumn {
		t.Errorf("row of %d cells", len(got[0]))
	}
	// Truncated or non-numeric SGR parameters clear prior fg and do not match valid colours.
	for _, vt := range []string{
		"\x1b[38;5;8m\x1b[38;2;1;2mx",
		"\x1b[38;5;8m\x1b[38;5;999mx",
		"\x1b[38;5;8m\x1b[38;5;?mx",
		"\x1b[38;5;8m\x1b[38:2:1:2mx",
		"\x1b[38;5;8m\x1b[38mx",
	} {
		if c := decode(vt)[0][0]; c.fg != 0 {
			t.Errorf("%q: fg %q, want empty", vt, c.fg.String())
		}
	}
	// Invalid UTF-8 bytes and multi-byte runes in nF escape finals decode like []rune(vt).
	if got := PlainText("\x1b(─ok"); got != "ok" {
		t.Errorf("multi-byte nF final: %q, want %q", got, "ok")
	}
	if got := PlainText("\xffa"); got != "\ufffda" {
		t.Errorf("invalid UTF-8: %q, want %q", got, "\ufffda")
	}
	// Empty-match regex still reports ok == true.
	c, err := compilePredicate(predicate{Regex: `^$`})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := c.eval(""); !ok || m != "" {
		t.Errorf("empty regex match: got (%q, %v), want (\"\", true)", m, ok)
	}
	cl, err := compilePredicate(predicate{LineRegex: `^$`})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := cl.eval("abc\n\ndef"); !ok || m != "" {
		t.Errorf("empty line regex match: got (%q, %v), want (\"\", true)", m, ok)
	}
}

func TestProfilesAreValidatedStrictly(t *testing.T) {
	good := map[string]string{}
	for _, k := range supported {
		b, err := embedded.ReadFile("profiles/" + k + ".toml")
		if err != nil {
			t.Fatal(err)
		}
		good[k] = string(b)
	}
	build := func(edit func(m map[string]string)) error {
		m := map[string]string{}
		for k, v := range good {
			m[k] = v
		}
		edit(m)
		fsys := fstest.MapFS{}
		for k, v := range m {
			fsys["p/"+k+".toml"] = &fstest.MapFile{Data: []byte(v)}
		}
		_, err := load(fsys, "p")
		return err
	}
	if err := build(func(map[string]string) {}); err != nil {
		t.Fatalf("the shipped profiles: %v", err)
	}
	for name, edit := range map[string]func(m map[string]string){
		"unknown field": func(m map[string]string) { m["pi"] += "\n[harness_extra]\nx = 1\n" },
		"unknown key": func(m map[string]string) {
			m["pi"] = strings.Replace(m["pi"], "ignore_dim = true", "ignore_dim = true\nignore_bold = true", 1)
		},
		"unknown operator": func(m map[string]string) {
			m["codex"] = strings.Replace(m["codex"], `{ contains = "Your trust`, `{ startswith = "Your trust`, 1)
		},
		"two operators": func(m map[string]string) {
			m["codex"] = strings.Replace(m["codex"], `{ contains = "Your trust decision will be saved" }`, `{ contains = "a", regex = "b" }`, 1)
		},
		"bad regex (RE2)": func(m map[string]string) {
			m["claude"] = strings.Replace(m["claude"], `first_option_regex = '^(❯ ?)?1\. '`, `first_option_regex = '(?=x)'`, 1)
		},
		"unknown recognizer": func(m map[string]string) {
			m["pi"] = strings.Replace(m["pi"], `"between_rules"`, `"terminal_emulator"`, 1)
		},
		"unknown region": func(m map[string]string) {
			m["codex"] = strings.Replace(m["codex"], `region = "whole"`, `region = "above_everything"`, 1)
		},
		"unknown effect": func(m map[string]string) {
			m["agy"] = strings.Replace(m["agy"], `effect = "at_rest"`, `effect = "type_enter"`, 1)
		},
		"override, no box": func(m map[string]string) { m["agy"] = strings.Replace(m["agy"], `box = ["empty", "draft"]`, ``, 1) },
		"missing harness":  func(m map[string]string) { delete(m, "shell") },
		"extra harness": func(m map[string]string) {
			m["opencode"] = strings.Replace(m["pi"], `kind = "pi"`, `kind = "opencode"`, 1)
		},
		"name and kind": func(m map[string]string) { m["pi"] = strings.Replace(m["pi"], `kind = "pi"`, `kind = "codex"`, 1) },
		"ambiguous app": func(m map[string]string) {
			m["pi"] = strings.Replace(m["pi"], `osc_apps = ["pi"]`, `osc_apps = ["codex"]`, 1)
		},
		"duplicate rule id": func(m map[string]string) {
			m["codex"] = strings.Replace(m["codex"], `"codex.trust_decision"`, `"codex.trust_folder"`, 1)
		},
		"foreign rule id": func(m map[string]string) {
			m["codex"] = strings.Replace(m["codex"], `"codex.trust_decision"`, `"claude.trust_decision"`, 1)
		},
		"duplicate state": func(m map[string]string) { m["pi"] += "\n[[states]]\nname = \"working\"\n" },
	} {
		if err := build(edit); err == nil {
			t.Errorf("%s: loaded, want an error", name)
		}
	}
}
