package store

import (
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
)

// Repository is one a project works in, as an appointment names it. Common is
// the Git directory every worktree of it shares, which tells it from any
// other; "" for a directory that is in none, known by Dir alone. Dir is the
// directory a person knows it by.
type Repository struct {
	Dir    string `json:"dir"`
	Common string `json:"common,omitempty"`
}

// AppointmentWord is one time somebody asked for an appointment, a change of
// it, or its end: when, who ran the command, and the user's own words.
type AppointmentWord struct {
	At    time.Time   `json:"at"`
	By    core.Handle `json:"by"`
	Asked string      `json:"asked"`
}

// Appointment is the user's word that the project of a desk has a Coordinator.
// There is one record per desk, and it is the only thing that says so: the
// name an agent goes by follows it, and what an agent may do for the project
// is read from it. It stands from Began until Ended is set; a desk with no
// record, or one that ended, is worked at as if there were none.
type Appointment struct {
	Desk  core.Desk        `json:"desk"`
	Began AppointmentWord  `json:"began"`
	Ended *AppointmentWord `json:"ended,omitempty"`
	// Repos are the repositories of the project, the only ones corex knows it
	// by; none when the user said that it has none.
	Repos []Repository `json:"repos"`
	// Harness, Model, and Effort are what a Coordinator is opened on; what is
	// empty comes from the role's routing. A Model or an Effort is always of a
	// named Harness.
	Harness core.Kind `json:"harness,omitempty"`
	Model   string    `json:"model,omitempty"`
	Effort  string    `json:"effort,omitempty"`
	// SinceSeq is the last entry of the Hub's inbox kept before it began:
	// what was kept until then is the project's as before.
	SinceSeq int64 `json:"since_seq"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Stands reports whether the project has a Coordinator by a's word now.
func (a Appointment) Stands() bool { return !a.Began.At.IsZero() && a.Ended == nil }

// deskDir is where what corex knows of the desk d is kept.
func (p Paths) deskDir(d core.Desk) string {
	return filepath.Join(p.Extensions(), "desks", hubDirHash(d.Hub), hubDirHash(d.Name))
}

func (p Paths) appointmentPath(d core.Desk) string {
	return filepath.Join(p.deskDir(d), "appointment.json")
}

// Appointment reads the record of the desk d; ok is false for one nobody was
// ever appointed for. One that cannot be read is an error, never none: none
// opens the project to every personal agent.
func (s Store) Appointment(d core.Desk) (a Appointment, ok bool, err error) {
	if d.IsZero() {
		return a, false, nil
	}
	ok, err = readJSON(s.P.appointmentPath(d), &a)
	return a, ok, err
}

// Appointments reads the records of the desks of the Hub directory hub, by
// desk: those that ended too.
func (s Store) Appointments(hub string) ([]Appointment, error) {
	base := filepath.Join(s.P.Extensions(), "desks", hubDirHash(hub))
	entries, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Appointment
	for _, ent := range entries {
		var a Appointment
		if ok, err := readJSON(filepath.Join(base, ent.Name(), "appointment.json"), &a); err != nil {
			return nil, err
		} else if ok {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b Appointment) int { return strings.Compare(a.Desk.Name, b.Desk.Name) })
	return out, nil
}

// PutAppointment records a. The caller holds LockEpicLifecycle, under which
// every command that the record permits or refuses reads it again.
func (s Store) PutAppointment(a Appointment) error {
	if a.Desk.IsZero() || a.Began.At.IsZero() || a.Began.Asked == "" {
		return errors.New("an appointment needs its desk, when it began, and the user's words")
	}
	return writeJSON(s.P.appointmentPath(a.Desk), a)
}
