package cli

import (
	"cmp"
	"slices"
	"strings"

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

// unknownWord is the usage error for a word that names nothing under group,
// with the words it may have meant.
func (r *Registry) unknownWord(group []string, word string) *fault.Error {
	kind := "command"
	if len(group) > 0 {
		kind = "verb for corex " + strings.Join(group, " ")
	}
	var full []string
	for _, s := range suggest(word, r.subcommandNames(group)) {
		full = append(full, strings.Join(append(append([]string{"corex"}, group...), s), " "))
	}
	return didYouMean(groupUsage(group, "unknown %s %s", kind, q(word)), full)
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
// flags it may have meant.
func (c *Command) unknownFlag(name string) *fault.Error {
	cands := []string{"json", "text", "help"}
	for _, f := range c.Flags {
		cands = append(append(cands, f.Name), f.Aliases...)
	}
	var full []string
	for _, s := range suggest(name, cands) {
		full = append(full, "--"+s)
	}
	return didYouMean(Usage(c, "unknown flag --%s", Visible(name)), full)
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
	return Help{}, r.unknownWord(words[:k], words[k])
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
