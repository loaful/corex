package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
)

// Only one value of an invocation can read stdin: for every command, each
// pair of its values that take "-" is a usage error (exit 2) that names
// both, before any caller lookup, Rex or amq call, or read of stdin. The
// second would otherwise read nothing and go on as if it were empty.
func TestTwoStdinReadersAreRefused(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)

	stdin := map[cli.Kind]bool{cli.KindBody: true, cli.KindFileOrDash: true, cli.KindInput: true, cli.KindJSON: true}
	pairs := map[string]bool{}
	for _, cmd := range registry().Commands {
		type reader struct{ name, arg, flag string }
		var readers []reader
		for _, a := range cmd.Args {
			if stdin[a.Kind] {
				readers = append(readers, reader{name: "<" + a.Name + ">", arg: a.Name})
			}
		}
		for _, f := range cmd.Flags {
			if stdin[f.Kind] {
				readers = append(readers, reader{name: "--" + f.Name, flag: f.Name})
			}
		}
		for i, x := range readers {
			for _, y := range readers[i+1:] {
				pairs[cmd.Name()+" "+x.name+" "+y.name] = true
				args := invocation(t, cmd, x.arg, x.flag, "-")
				drop := "--" + y.flag + "="
				kept := args[:0]
				for _, w := range args {
					if !strings.HasPrefix(w, drop) {
						kept = append(kept, w)
					}
				}
				args = append(kept, drop+"-")
				var o, e bytes.Buffer
				in := &countingReader{}
				r := result{code: run(args, out.Streams{Stdout: &o, Stderr: &e}, os.Getenv, in)}
				r.stdout, r.stderr = o.String(), e.String()
				env := decode(t, args, r)
				if in.reads > 0 {
					t.Errorf("%q read stdin", args)
				}
				if r.code != 2 || env.code() != "usage" || !strings.Contains(env.Error.Message, x.name) || !strings.Contains(env.Error.Message, y.name) || !strings.Contains(env.Error.Message, "stdin") {
					t.Errorf("%q: exit %d %+v, want 2 usage naming %s and %s", args, r.code, env.Error, x.name, y.name)
				}
			}
		}
	}
	for _, want := range []string{"agent summon --body --asked", "consult open --asked --brief", "epic open --goal --asked", "epic refresh --summary --progress", "hub send --body --input"} {
		if !pairs[want] {
			t.Errorf("%s was not tried: %v", want, pairs)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a refused call ran rex or amq")
	}
	// What --input sets counts with --input itself.
	asTheUser(t)
	r := invoke(t, `{"name":"q","asked":"-"}`, "consult", "open", "--input", "-")
	if env := decode(t, nil, r); r.code != 2 || env.code() != "usage" || !strings.Contains(env.Error.Message, "--input") {
		t.Errorf("--input - setting asked to -: exit %d %+v", r.code, env.Error)
	}
	// One reader is fine: past the check, the run fails on what comes next.
	r = invoke(t, "the user's words", "consult", "open", "q", "--asked", "-", "--brief", "look at it")
	if env := decode(t, nil, r); env.code() == "usage" || env.code() == "invalid_input" {
		t.Errorf("one reader: exit %d %+v", r.code, env.Error)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("one reader never got as far as rex, so the marker proves nothing: %+v", r)
	}
}

// countingReader is a stdin that counts its reads.
type countingReader struct{ reads int }

func (r *countingReader) Read([]byte) (int, error) { r.reads++; return 0, io.EOF }
