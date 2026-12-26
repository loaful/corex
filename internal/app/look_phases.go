package app

import (
	"fmt"
	"strings"
	"time"
)

// slowLook is how long a watcher's look may take before its phases are
// logged though it finished: a look every watchEvery is too many to log.
const slowLook = 2 * time.Second

// lookPhases times one look of the session watcher phase by phase, on the
// wall clock (tests freeze Env.Now).
type lookPhases struct {
	began, last time.Time
	names       []string
	took        map[string]time.Duration
}

func startPhases() *lookPhases {
	now := time.Now()
	return &lookPhases{began: now, last: now, took: map[string]time.Duration{}}
}

// end closes the phase that ran since the last end, or since the start.
func (p *lookPhases) end(name string) {
	now := time.Now()
	p.names = append(p.names, name)
	p.took[name] = now.Sub(p.last)
	p.last = now
}

// logLook writes the one line of a look that failed, was cut short (why), or
// took slowLook: how long it took and each phase of it, in order in the
// detail and as numbers in phases_ms. A phase it did not reach is absent.
func (e Env) logLook(keepers []agent, p *lookPhases, why error) {
	total := time.Since(p.began)
	if why == nil && total < slowLook || len(keepers) == 0 {
		return
	}
	ms := map[string]int64{"total": total.Milliseconds()}
	var parts []string
	for _, n := range p.names {
		ms[n] = p.took[n].Milliseconds()
		parts = append(parts, fmt.Sprintf("%s %d ms", n, ms[n]))
	}
	detail := fmt.Sprintf("took %d ms (%s)", ms["total"], strings.Join(parts, ", "))
	if why != nil {
		detail += ": " + why.Error()
	}
	e.wdAppend(keepers[0], agent{}, "look", "", detail, map[string]any{"phases_ms": ms})
}
