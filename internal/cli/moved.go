package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// Moved is a command as an earlier version took it: under words that are gone,
// or with flags that are. An invocation that uses either runs nothing and is
// refused with the whole command of today (refuseMoved).
type Moved struct {
	Path []string // its words then
	Now  []string // its words now; nil when they are the same
	// Flags are those this version does not take, by name.
	Flags map[string]MovedFlag
	// Object writes an object that a JSON flag took (MovedFlag.JSON) as
	// arguments of today; nil when it cannot be read as one.
	Object func(raw []byte) []string
	// Check refuses an old form that says what its command of today cannot
	// (was: the old flags' values by name; first: the first argument); nil or a
	// nil error lets it be answered with that command.
	Check func(ctx *Ctx, was map[string]string, first string) error
}

// MovedFlag is a flag of an earlier version. With none of To, Arg, and JSON it
// says nothing any more and is left out.
type MovedFlag struct {
	Bool bool   // it took no value
	To   string // the flag it is now
	Arg  bool   // its value is an argument now, several when it names them with commas
	JSON bool   // its value is an object: inline, @FILE, or - (Moved.Object)
	// Beside is the flag that carries what this one said: without it on the
	// line, the command of today shows it with nothing filled in.
	Beside string
	Why    string // one sentence for the caller
}

// movedHintMax bounds the command of today that a refusal's hint repeats. Its
// next step is always whole, the caller's text included, however long.
const movedHintMax = 2 << 10

func (r *Registry) movedAt(words []string) *Moved {
	var best *Moved
	for i := range r.Moved {
		m := &r.Moved[i]
		if len(m.Path) <= len(words) && slices.Equal(m.Path, words[:len(m.Path)]) && (best == nil || len(m.Path) > len(best.Path)) {
			best = m
		}
	}
	return best
}

// refuseMoved refuses args, which use a command or a flag of an earlier version
// (Registry.Moved), with the whole command as this version takes it as the next
// step; nil for every other invocation. It reads stdin only for an object that
// the old command took from there.
func (r *Registry) refuseMoved(ctx *Ctx, args []string) *fault.Error {
	var lead, globals []string
	at := len(args)
	for i, a := range args {
		if isGlobal(a) {
			globals = append(globals, a)
			continue
		}
		if strings.HasPrefix(a, "-") {
			at = i
			break
		}
		lead = append(lead, a)
	}
	if to := r.route(args); to.cmd != nil && len(to.cmd.Args) > 0 && to.cmd.Args[0].Kind == KindCommand { // help, schema
		if m := r.movedAt(lead[len(to.cmd.Path):]); m != nil && m.Now != nil {
			next := slices.Concat(to.cmd.Path, m.Now, lead[len(to.cmd.Path)+len(m.Path):], globals, args[at:])
			return movedFault("corex "+strings.Join(m.Path, " ")+" is now corex "+strings.Join(m.Now, " "), next)
		}
		return nil
	}
	m := r.movedAt(lead)
	if m == nil {
		return nil
	}
	now := m.Now
	if now == nil {
		now = m.Path
	}
	cmd := r.Find(now...)
	pos, flags, why := slices.Clone(lead[len(m.Path):]), slices.Clone(globals), ""
	if m.Now != nil {
		why = "corex " + strings.Join(m.Path, " ") + " is now corex " + strings.Join(now, " ")
	}
	was := map[string]string{}
	var beside []string
	for i := at; i < len(args); i++ {
		w := args[i]
		if w == "--" {
			flags = append(flags, args[i:]...)
			break
		}
		if isGlobal(w) {
			flags = append(flags, w)
			continue
		}
		if w == "-" || !strings.HasPrefix(w, "--") {
			pos = append(pos, w)
			continue
		}
		name, val, hasVal := strings.Cut(w[2:], "=")
		old, gone := m.Flags[name]
		takes := gone && !old.Bool
		if !gone {
			f := cmd.flag(name)
			takes = f != nil && f.Kind != KindBool
		}
		if takes && !hasVal && i+1 < len(args) {
			i++
			val = args[i]
		}
		if !gone {
			if name == "input" {
				now, hit := m.inputNow(val, was)
				if why == "" {
					why = hit
				}
				if hasVal {
					w = "--input=" + now
				}
				val = now
			}
			switch {
			case hasVal:
				flags = append(flags, w)
			case takes:
				flags = append(flags, w, val)
			default:
				flags = append(flags, w)
			}
			continue
		}
		if why == "" {
			why = old.Why
		}
		was[name] = val
		switch {
		case old.Arg:
			pos = append(pos, strings.FieldsFunc(val, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })...)
		case old.JSON:
			var words []string
			if raw, err := readInput(val, ctx.Stdin); err == nil {
				words = m.Object(raw)
			}
			if words == nil {
				return movedFault(why+", and --"+name+" holds no object it could be written from", append(slices.Clone(now), "--help"))
			}
			pos = append(pos, words...)
		case old.To != "" && old.Bool:
			flags = append(flags, "--"+old.To)
		case old.To != "":
			flags = append(flags, "--"+old.To, val)
		case old.Beside != "":
			beside = append(beside, old.Beside)
		}
	}
	if why == "" {
		return nil
	}
	if err := m.check(ctx, was, pos); err != nil {
		return err
	}
	for _, f := range beside {
		if !slices.Contains(flags, "--"+f) {
			flags = append(flags, "--"+f, "N")
		}
	}
	return movedFault(why, slices.Concat(now, pos, flags))
}

func (m *Moved) check(ctx *Ctx, was map[string]string, pos []string) *fault.Error {
	if m.Check == nil {
		return nil
	}
	first := was[""]
	if len(pos) > 0 {
		first = pos[0]
	}
	if err := m.Check(ctx, was, first); err != nil {
		return asFault(err)
	}
	return nil
}

// refuseMovedInput is refuseMoved for the object raw, which --input of c read
// from wherever it stood, among c's words rest: old keys in it are answered
// with the whole command, the object inline.
func (c *Command) refuseMovedInput(ctx *Ctx, rest []string, raw []byte) *fault.Error {
	if c.moved == nil {
		return nil
	}
	was := map[string]string{}
	now, why := c.moved.inputNow(string(raw), was)
	if why == "" {
		return nil
	}
	words, pos := slices.Clone(rest), []string(nil)
	for i, w := range words {
		switch {
		case w == "--input" && i+1 < len(words):
			words[i+1] = now
		case strings.HasPrefix(w, "--input="):
			words[i] = "--input=" + now
		}
	}
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		pos = rest[:1]
	}
	if err := c.moved.check(ctx, was, pos); err != nil {
		return err
	}
	return movedFault(why, slices.Concat(c.Path, words))
}

// inputNow is an --input object with each key of an earlier version as this one
// takes it, and why the first of them changed; raw itself and "" when it has
// none. It adds the old keys' values to was, and under "" the session it names.
func (m *Moved) inputNow(raw string, was map[string]string) (now, why string) {
	var in map[string]json.RawMessage
	if !strings.HasPrefix(strings.TrimSpace(raw), "{") || json.Unmarshal([]byte(raw), &in) != nil {
		return raw, ""
	}
	var session string
	if json.Unmarshal(in["session"], &session) == nil {
		was[""] = session
	}
	for name, f := range m.Flags {
		key := strings.ReplaceAll(name, "-", "_")
		v, ok := in[key]
		if !ok || f.Arg {
			continue // an argument keeps its key
		}
		delete(in, key)
		was[name] = strings.Trim(string(v), `"`)
		if f.To != "" {
			in[strings.ReplaceAll(f.To, "-", "_")] = v
		}
		if why == "" || f.To != "" {
			why = f.Why
		}
	}
	if why == "" {
		return raw, ""
	}
	b, err := json.Marshal(in)
	if err != nil {
		return raw, ""
	}
	return string(b), why
}

func movedFault(why string, words []string) *fault.Error {
	line := []string{"corex"}
	for _, w := range words {
		line = append(line, core.ShellWord(w))
	}
	next := strings.Join(line, " ")
	hint := "nothing ran: run `" + next + "`"
	if len(next) > movedHintMax {
		hint = "nothing ran: run next_action, which is your command as corex takes it now"
	}
	return fault.New(fault.Usage, "%s", why).WithHint(hint).WithNext(next)
}

// Parses reports why args are no invocation this version takes: an unknown word
// or flag, a value of the wrong kind, a missing one. It runs nothing.
func (r *Registry) Parses(args []string) error {
	to := r.route(args)
	if to.cmd == nil {
		return Usage(nil, "no such command")
	}
	if r.ScanGlobals(args).Help {
		return nil
	}
	_, err := to.cmd.parse(to.rest)
	return err
}
