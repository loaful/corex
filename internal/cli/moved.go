package cli

import (
	"encoding/json"
	"io"
	"slices"
	"strings"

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
	// arguments of today.
	Object func(raw []byte) []string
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

// movedNextMax bounds the command of today that a refusal names, movedWordMax
// each word of one that is longer: a text over it is named as @FILE.
const (
	movedNextMax = 8 << 10
	movedWordMax = 512
)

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
func (r *Registry) refuseMoved(args []string, stdin io.Reader) *fault.Error {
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
			if name == "input" && !hasVal {
				var hit string
				if val, hit = m.inputNow(val); why == "" {
					why = hit
				}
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
		switch {
		case old.Arg:
			pos = append(pos, strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ' ' })...)
		case old.JSON:
			raw, err := readInput(val, stdin)
			if err == nil {
				pos = append(pos, m.Object(raw)...)
			}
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
	for _, f := range beside {
		if !slices.Contains(flags, "--"+f) {
			flags = append(flags, "--"+f, "N")
		}
	}
	return movedFault(why, slices.Concat(now, pos, flags))
}

// inputNow is an inline --input object with each key of an earlier version as
// this one takes it, and why the first of them changed; raw itself and "" when
// it has none.
func (m *Moved) inputNow(raw string) (now, why string) {
	var in map[string]json.RawMessage
	if !strings.HasPrefix(strings.TrimSpace(raw), "{") || json.Unmarshal([]byte(raw), &in) != nil {
		return raw, ""
	}
	for name, f := range m.Flags {
		key := strings.ReplaceAll(name, "-", "_")
		v, ok := in[key]
		if !ok || f.Arg {
			continue // an argument keeps its key
		}
		delete(in, key)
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

// movedKey is the usage error for key, a key of --input that an earlier version
// took from a file or stdin; nil for any other.
func (c *Command) movedKey(key string) *fault.Error {
	if c.moved == nil {
		return nil
	}
	f, ok := c.moved.Flags[strings.ReplaceAll(key, "_", "-")]
	if !ok || f.Arg {
		return nil
	}
	hint := "run the same command without the key " + q(key)
	if f.To != "" {
		hint = "run the same command with the key " + q(strings.ReplaceAll(f.To, "-", "_")) + " in its place"
	}
	return Usage(c, "--input %s: %s", q(key), f.Why).WithHint(hint)
}

func movedFault(why string, words []string) *fault.Error {
	line := func() string {
		s := []string{"corex"}
		for _, w := range words {
			s = append(s, core.ShellWord(w))
		}
		return strings.Join(s, " ")
	}
	next := line()
	hint := "nothing ran: run `" + next + "`"
	if len(next) > movedNextMax {
		for i, w := range words {
			if len(w) > movedWordMax {
				words[i] = "@FILE"
			}
		}
		next = line()
		hint = "nothing ran: run `" + next + "`, with your text as it was for @FILE"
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
