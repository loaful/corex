package cli

import (
	"slices"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// renamedNextMax bounds the rewritten command a refusal of an old word names:
// a longer one (a message body on the line) is named by its command alone.
const renamedNextMax = 1 << 10

// current is args with every word an earlier version used (Renamed) as this
// one writes it: the group they lead with, the flags, and the names --fields
// takes. An argument and the value of any other flag are the caller's own, and
// stay.
func (r *Registry) current(args []string) []string {
	now := slices.Clone(args)
	r.currentGroup(now)
	to := r.route(now)
	if to.cmd == nil {
		return now
	}
	if len(to.cmd.Args) > 0 && to.cmd.Args[0].Kind == KindCommand { // schema, help
		r.currentGroup(now[len(now)-len(to.rest):])
	}
	for i := len(now) - len(to.rest); i < len(now); i++ {
		if now[i] == "--" {
			break
		}
		if !strings.HasPrefix(now[i], "--") {
			continue
		}
		name, val, hasVal := strings.Cut(now[i][2:], "=")
		f := to.cmd.flag(name)
		if f == nil {
			if f = to.cmd.flag(r.Renamed[name]); f == nil {
				continue
			}
			now[i] = "--" + f.Name
			if hasVal {
				now[i] += "=" + val
			}
		}
		switch {
		case f.Kind == KindBool:
		case f.Kind == KindFields && hasVal:
			now[i] = "--" + f.Name + "=" + to.cmd.currentFields(val, r.Renamed)
		case f.Kind == KindFields && i+1 < len(now):
			i++
			now[i] = to.cmd.currentFields(now[i], r.Renamed)
		case !hasVal:
			i++ // its value
		}
	}
	return now
}

// currentGroup writes the group that words lead with as it is now, in place.
func (r *Registry) currentGroup(words []string) {
	i := slices.IndexFunc(words, func(w string) bool { return !isGlobal(w) && w != "--" })
	if i < 0 {
		return
	}
	if to, ok := r.Renamed[words[i]]; ok && !r.isGroup(words[i:i+1]) && r.isGroup([]string{to}) {
		words[i] = to
	}
}

// currentFields is a --fields value with each name c's data no longer has as
// it is now.
func (c *Command) currentFields(value string, renamed map[string]string) string {
	fields := strings.Split(value, ",")
	for i, f := range fields {
		f = strings.TrimSpace(f)
		if to := renamed[f]; to != "" && !c.allowedFields[f] && c.allowedFields[to] {
			fields[i] = to
		}
	}
	return strings.Join(fields, ",")
}

// refuseRenamed refuses args, which use a word of an earlier version, with the
// command as this one takes it (current) as the next step; nil for every other
// invocation. No old word works: two names for one thing are two things to a
// reader.
func (r *Registry) refuseRenamed(args []string) *fault.Error {
	now := r.current(args)
	i := 0
	for i < len(now) && now[i] == args[i] {
		i++
	}
	if i == len(now) {
		return nil
	}
	words := []string{"corex"}
	for _, w := range now {
		words = append(words, core.ShellWord(w))
	}
	next := strings.Join(words, " ")
	hint := "run `" + next + "`"
	if to := r.route(now); len(next) > renamedNextMax && to.cmd != nil {
		next = "corex " + to.cmd.Name() + " --help"
		hint = "run the same command in today's words, `corex " + to.cmd.Name() + "`, with its text as it was"
	}
	was, is := args[i], now[i]
	if w, _, _ := strings.Cut(was, "="); !strings.HasPrefix(is, w) {
		is, _, _ = strings.Cut(is, "=")
		was = w
	}
	return fault.New(fault.Usage, "%s is now %s", q(was), q(is)).WithHint(hint).WithNext(next)
}

// renamedKey is the usage error for key, a key of --input that an earlier
// version took; nil for any other.
func (c *Command) renamedKey(key string) *fault.Error {
	to := c.renamed[strings.ReplaceAll(key, "_", "-")]
	if to == "" || c.arg(to) == nil && c.flag(to) == nil {
		return nil
	}
	to = q(strings.ReplaceAll(to, "-", "_"))
	return Usage(c, "--input %s is now %s", q(key), to).WithHint("run the same command with the key " + to + " in its place")
}
