package acp

import (
	"strings"
	"testing"
	"time"
)

// A session and its Epic are named by the first line that says something, as
// Markdown shows it.
func TestTitle(t *testing.T) {
	for text, want := range map[string]string{
		"Fix the login":                          "Fix the login",
		"# Fix the login":                        "Fix the login",
		"\n\n## Fix the   login ##\n\nIt fails.": "Fix the login",
		"###### Fix":                             "Fix",
		"# 修复登录\n\n说明":                           "修复登录",
		"> - [ ] Fix the login":                  "Fix the login",
		">Fix\n>it":                              "Fix",
		"- [x] Fix":                              "Fix",
		"* Fix\n* Test":                          "Fix",
		"1. Fix\n2. Test":                        "Fix",
		"**Fix** the _login_ ~~now~~":            "Fix the login now",
		"***Fix*** it, *please*.":                "Fix it, please.",
		"**Fix it.** Then test":                  "Fix it. Then test",
		"修复**登录**问题":                             "修复登录问题",
		"# Fix `__init__` in ``a`b``":            "Fix __init__ in a`b",
		"**Fix `a*b` now**":                      "Fix a*b now",
		"Fix [the login](https://x.test/a_(b))!": "Fix the login!",
		"![**shot**](a.png) of the login":        "shot of the login",
		"---\n# Fix":                             "Fix",
		"```go\nfunc main() {}\n```":             "func main() {}",
		"Fix\n===":                               "Fix",
		"#\n\nFix":                               "Fix",

		// No Markdown, or none that is closed.
		"#123 fix":                "#123 fix",
		"C# port of F#":           "C# port of F#",
		">= 3 retries fail":       ">= 3 retries fail",
		">5 users at once":        ">5 users at once",
		"-v prints nothing":       "-v prints nothing",
		"*.go and *.md":           "*.go and *.md",
		"src/**/*.go":             "src/**/*.go",
		"**/*.go in **/":          "**/*.go in **/",
		"a * b * c":               "a * b * c",
		"2*3 and 4*5":             "2*3 and 4*5",
		"rename snake_case_name":  "rename snake_case_name",
		"why is __init__.py read": "why is __init__.py read",
		"an array[0](x":           "an array[0](x",
		"see [1] and a [draft]":   "see [1] and a [draft]",
		"a ` alone, ** too":       "a ` alone, ** too",
		"~/x and ~/y":             "~/x and ~/y",
		"/fix the login":          "/fix the login",
		"<b>Fix</b>":              "<b>Fix</b>",

		// Marks alone are still a name.
		"###":         "###",
		"---":         "---",
		"```\n```":    "```",
		"****":        "****",
		"#\n":         "#",
		"[](x)\n\n\n": "[](x)",
	} {
		if got := title(text); got != want {
			t.Errorf("title(%q) = %q, want %q", text, got, want)
		}
	}
	fits := strings.Repeat("词", titleMax)
	if got := title("# **" + fits + "**"); got != fits {
		t.Errorf("a title only its marks made long: %q, want %q", got, fits)
	}
	if got, want := title("# **"+fits+"词**"), strings.Repeat("词", titleMax-1)+"…"; got != want {
		t.Errorf("a long title: %q, want %q", got, want)
	}
	start := time.Now()
	if title(strings.Repeat("*a ", promptMax/3)); time.Since(start) > time.Second {
		t.Errorf("a line of %d bytes took %s", promptMax, time.Since(start))
	}
}

// A title is never empty, whatever the text: an empty one says the session
// has none yet, and names no Epic.
func FuzzTitle(f *testing.F) {
	for _, s := range []string{"# a", "**", "[](x)", "`` ` ``", "> - #", "_a_ __b__", "![[]]()"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if strings.TrimSpace(s) == "" {
			return // promptText refuses it
		}
		if got := title(s); got == "" || len([]rune(got)) > titleMax || strings.ContainsAny(got, "\n\r\t") {
			t.Errorf("title(%q) = %q", s, got)
		}
	})
}
