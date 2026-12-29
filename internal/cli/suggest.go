package cli

import (
	"cmp"
	"slices"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// suggest is the few candidates a mistyped word most likely meant: those
// within a small edit distance of it (one edit for a word of up to four
// letters, two beyond; a swap of neighbours is one), and those it begins,
// nearest first.
func suggest(word string, candidates []string) []string {
	type scored struct {
		c string
		d int
	}
	limit := 1
	if len(word) > 4 {
		limit = 2
	}
	var hits []scored
	for _, c := range candidates {
		if c == word {
			continue
		}
		d := editDistance(word, c)
		if d > limit && !(len(word) >= 2 && strings.HasPrefix(c, word)) {
			continue
		}
		hits = append(hits, scored{c, d})
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return cmp.Compare(a.d, b.d) })
	var out []string
	for _, h := range hits {
		if !slices.Contains(out, h.c) {
			out = append(out, h.c)
		}
		if len(out) == 3 {
			break
		}
	}
	return out
}

// editDistance is the optimal string alignment distance of a and b: the
// fewest insertions, deletions, substitutions, and swaps of neighbours.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ra)][len(rb)]
}

// didYouMean adds what a mistyped word may have meant to its usage error:
// the hint asks, and details.suggestions lists each, as the caller would
// type it.
func didYouMean(e *fault.Error, suggestions []string) *fault.Error {
	if len(suggestions) == 0 {
		return e
	}
	quoted := make([]string, len(suggestions))
	for i, s := range suggestions {
		quoted[i] = "`" + s + "`"
	}
	hint := "did you mean " + strings.Join(quoted, " or ") + "?"
	if e.Hint != "" {
		hint += " " + e.Hint
	}
	return e.WithHint(hint).With("suggestions", suggestions)
}

// meant is didYouMean for one word of a command line: when only one thing can
// have been meant, the next step is the whole command with it, and the caller's
// other words (after) as they were.
func meant(e *fault.Error, before, suggestions, after []string) *fault.Error {
	e = didYouMean(e, suggestions)
	if len(suggestions) != 1 {
		return e
	}
	line := slices.Clone(before)
	line = append(line, suggestions[0])
	for _, w := range after {
		line = append(line, core.ShellWord(w))
	}
	next := strings.Join(line, " ")
	if len(next) > movedHintMax {
		return e
	}
	return e.WithNext(next)
}

// unknownWord is the usage error for a word that names nothing under group,
// with the words it may have meant; after is what followed it.
func (r *Registry) unknownWord(group []string, word string, after []string) *fault.Error {
	kind := "command"
	if len(group) > 0 {
		kind = "verb for corex " + strings.Join(group, " ")
	}
	var full []string
	for _, s := range suggest(word, r.subcommandNames(group)) {
		full = append(full, strings.Join(append(append([]string{"corex"}, group...), s), " "))
	}
	return meant(groupUsage(group, "unknown %s %s", kind, q(word)), nil, full, after)
}

// unknownGroupFlag is the usage error for flag, given to a group (or to
// corex itself) that takes no flag but --json, --text, --help, and at the
// root --version, with those it may have meant.
func (r *Registry) unknownGroupFlag(group []string, flag string) *fault.Error {
	cands := []string{"json", "text", "help"}
	if len(group) == 0 {
		cands = append(cands, "version")
	}
	name, _, _ := strings.Cut(strings.TrimLeft(flag, "-"), "=")
	var full []string
	for _, s := range suggest(name, cands) {
		full = append(full, "--"+s)
	}
	return didYouMean(groupUsage(group, "unknown flag %s", Visible(flag)), full)
}

// childHint adds to err, the failure of c's arguments, the subcommands of
// c that its first word may have meant (corex epic amend aprove: approve),
// keeping err's code.
func (r *Registry) childHint(c *Command, rest []string, err *fault.Error) *fault.Error {
	i := slices.IndexFunc(rest, func(w string) bool { return !isGlobal(w) })
	if i < 0 || strings.HasPrefix(rest[i], "-") {
		return err
	}
	var full []string
	for _, s := range suggest(rest[i], r.subcommandNames(c.Path)) {
		full = append(full, "corex "+c.Name()+" "+s)
	}
	return didYouMean(err, full)
}

// unknownFlag is the usage error for a flag c does not declare, with the
// flags it may have meant; it is words[i] of c's own words.
func (c *Command) unknownFlag(name string, words []string, i int) *fault.Error {
	cands := []string{"json", "text", "help"}
	for _, f := range c.Flags {
		cands = append(append(cands, f.Name), f.Aliases...)
	}
	var full []string
	for _, s := range suggest(name, cands) {
		full = append(full, "--"+s)
	}
	before := []string{"corex " + c.Name()}
	for _, w := range c.ownWords(words[:i]) {
		before = append(before, core.ShellWord(w))
	}
	after := c.ownWords(words[i+1:])
	if _, val, ok := strings.Cut(words[i], "="); ok {
		after = slices.Insert(after, 0, val)
	}
	return meant(Usage(c, "unknown flag --%s", Visible(name)), before, full, after)
}

// ownWords is words without the global flags that stand among them; one that is
// the value of a flag of c stays.
func (c *Command) ownWords(words []string) []string {
	var own []string
	for i := 0; i < len(words); i++ {
		if isGlobal(words[i]) {
			continue
		}
		own = append(own, words[i])
		if f := c.flag(strings.TrimPrefix(words[i], "--")); f != nil && strings.HasPrefix(words[i], "--") && f.Kind != KindBool && i+1 < len(words) {
			i++
			own = append(own, words[i])
		}
	}
	return own
}

// HelpFor is the help page words name: a command's, a group's, or with no
// words the root's. Words that name neither are a usage error with what
// they may have meant.
func (r *Registry) HelpFor(words []string) (Help, error) {
	if len(words) == 0 {
		return r.groupHelp(nil), nil
	}
	if c := r.Find(words...); c != nil {
		return r.commandHelp(c), nil
	}
	if r.isGroup(words) {
		return r.groupHelp(words), nil
	}
	k := 0
	for k < len(words) && r.isGroup(words[:k+1]) {
		k++
	}
	return Help{}, r.unknownWord(words[:k], words[k], nil)
}

// versionFlag reports whether args ask for the version the way most CLIs
// take it: --version or -V before any command word (global flags may come
// first), and returns the args for `version`.
func versionFlag(args []string) ([]string, bool) {
	i := slices.IndexFunc(args, func(w string) bool { return !isGlobal(w) })
	if i < 0 || args[i] != "--version" && args[i] != "-V" {
		return args, false
	}
	return slices.Concat([]string{"version"}, args[:i], args[i+1:]), true
}
