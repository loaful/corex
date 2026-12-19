package amq

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

// priorReadMessage is readMessage as corex had it before header reads shared
// their buffer: the reference the shared-buffer read must match byte for
// byte, since a body's digest proves a message's provenance.
func priorReadMessage(r io.Reader) (Header, *bufio.Reader, error) {
	br := bufio.NewReader(io.LimitReader(r, MaxMessage))
	line, err := br.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return Header{}, nil, err
	}
	if strings.TrimRight(line, "\r\n") != "---json" {
		return Header{}, nil, errors.New("message has no JSON header")
	}
	dec := json.NewDecoder(br)
	var h Header
	if err := dec.Decode(&h); err != nil {
		return Header{}, nil, fmt.Errorf("decode message header: %w", err)
	}
	rest := bufio.NewReader(io.MultiReader(dec.Buffered(), br))
	for {
		b, err := rest.ReadByte()
		if err != nil {
			return Header{}, nil, errors.New("message header is not closed")
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		if b != '-' {
			return Header{}, nil, errors.New("message header is not closed")
		}
		var tail [2]byte
		if _, err := io.ReadFull(rest, tail[:]); err != nil || tail != [2]byte{'-', '-'} {
			return Header{}, nil, errors.New("message header is not closed")
		}
		return h, rest, nil
	}
}

type readResult struct {
	h    Header
	body string
	err  string
}

func readBoth(msg string) (prior, now readResult) {
	h, rest, err := priorReadMessage(strings.NewReader(msg))
	prior = readResult{h: h}
	if err != nil {
		prior.err = err.Error()
	} else {
		b, _ := io.ReadAll(rest)
		prior.body = string(b)
	}
	h, err = readMessage(strings.NewReader(msg), func(_ Header, rest io.Reader) error {
		b, err := io.ReadAll(rest)
		now.body = string(b)
		return err
	})
	now.h = h
	if err != nil {
		now.err, now.body = err.Error(), ""
	}
	if hh, err := readHeader(strings.NewReader(msg)); (err == nil) != (now.err == "") || !reflect.DeepEqual(hh, now.h) {
		now.err += " (readHeader disagrees)"
	}
	return prior, now
}

// A header read sharing its buffer reads what the read before it did: the
// same header, the same body from the same byte, the same refusal.
func TestReadMessageMatchesThePriorRead(t *testing.T) {
	header := `{"schema":1,"id":"m","from":"codex-01","to":["claude-02"],"thread":"t","subject":"s","created":"2026-12-18T00:00:00Z","labels":["corex"],"context":{"corex":{"token":"abc"}}}`
	big := `{"schema":1,"id":"m","from":"a","to":["b"],"thread":"t","subject":"` + strings.Repeat("x", 9000) + `","created":"2026-12-18T00:00:00Z","labels":[]}`
	cases := map[string]string{
		"plain":                     "---json\n" + header + "\n---\nbody\n",
		"crlf":                      "---json\r\n" + header + "\r\n---\r\nbody\r\n",
		"a header over 4 KB":        "---json\n" + big + "\n---\n" + strings.Repeat("b", 5000),
		"spaces before the fence":   "---json\n" + header + " \t\r\n \n---\nbody",
		"a body starting with ---":  "---json\n" + header + "\n---\n---\nmore",
		"the fence right after":     "---json\n" + header + "---body",
		"no body":                   "---json\n" + header + "\n---",
		"pretty-printed header":     "---json\n{\n  \"schema\": 1,\n  \"id\": \"m\"\n}\n---\n\nbody",
		"no header":                 "hello\n",
		"empty":                     "",
		"only the opening line":     "---json",
		"an unclosed header":        "---json\n" + header + "\n",
		"a fence of two dashes":     "---json\n" + header + "\n--",
		"garbage after the header":  "---json\n" + header + "\nxx---\n",
		"bad json":                  "---json\n{\"schema\":\n---\n",
		"a long first line":         strings.Repeat("-", 5000) + "\n" + header + "\n---\n",
		"a fence with many CRs":     "---json" + strings.Repeat("\r", 5000) + "\n" + header + "\n---\nbody",
		"a long fence then text":    "---json" + strings.Repeat("\r", 5000) + "x\n" + header + "\n---\nbody",
		"a fence with CRs then eof": "---json" + strings.Repeat("\r", 9000),
		"a fence with a CR inside":  "---js\ron\n" + header + "\n---\n",
		"opening line then eof":     "---json\n",
		"a second object":           "---json\n" + header + header + "\n---\n",
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			prior, now := readBoth(msg)
			if !reflect.DeepEqual(prior, now) {
				t.Fatalf("prior %+v\nnow   %+v", prior, now)
			}
		})
	}
	// And any message built from those parts, cut anywhere.
	parts := []string{"---json", "\n", "\r\n", header, big, " ", "\t", "---", "--", "-", "body", "{", "}", "x", strings.Repeat("\r", 4500)}
	rng := rand.New(rand.NewPCG(13, 33))
	for i := 0; i < 3000; i++ {
		var b strings.Builder
		for n := rng.IntN(8); n >= 0; n-- {
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		msg := b.String()
		if rng.IntN(3) == 0 {
			msg = "---json\n" + header + msg
		}
		if rng.IntN(4) == 0 && len(msg) > 0 {
			msg = msg[:rng.IntN(len(msg))]
		}
		if prior, now := readBoth(msg); !reflect.DeepEqual(prior, now) {
			t.Fatalf("%q:\nprior %+v\nnow   %+v", msg, prior, now)
		}
	}
}

// A header read allocates no buffer of its own: the readers are shared.
func TestReadHeaderSharesItsBuffer(t *testing.T) {
	msg := "---json\n" + `{"schema":1,"id":"m","from":"a","to":["b"],"thread":"t","subject":"s","created":"2026-12-18T00:00:00Z","labels":[]}` + "\n---\nbody\n"
	r := strings.NewReader(msg)
	read := func() {
		r.Reset(msg)
		if _, err := readHeader(r); err != nil {
			t.Fatal(err)
		}
	}
	read()
	// The race detector drops some pooled readers, so the bound leaves room
	// for one; the prior read allocated two 4 KB readers each time.
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			read()
		}
	})
	if n := res.AllocedBytesPerOp(); n > 6000 {
		t.Errorf("a header read allocates %d bytes: its readers are not shared", n)
	}
}
