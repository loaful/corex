package store

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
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

// Appointment is the user's word that a project has a Coordinator.
// There is one record per project, and it is the only thing that says so: the
// name an agent goes by follows it, and what an agent may do for the project
// is read from it. It stands from Began until Ended is set; a project with no
// record, or one that ended, is worked at as if there were none.
type Appointment struct {
	Project core.Project     `json:"desk"`
	Began   AppointmentWord  `json:"began"`
	Ended   *AppointmentWord `json:"ended,omitempty"`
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
	// EndedSeq is the last entry kept as it ended: the unanswered tasks up to it
	// went back to whoever sent them. nil until that is settled.
	EndedSeq *int64 `json:"ended_seq,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Stands reports whether the project has a Coordinator by a's word now.
func (a Appointment) Stands() bool { return !a.Began.At.IsZero() && a.Ended == nil }

// projectDir is where what corex knows of the project d is kept.
func (p Paths) projectDir(d core.Project) string {
	return filepath.Join(p.Extensions(), "desks", hubDirHash(d.Hub), hubDirHash(d.Name))
}

func (p Paths) appointmentPath(d core.Project) string {
	return filepath.Join(p.projectDir(d), "appointment.json")
}

// Appointment reads the record of the project d; ok is false for one nobody was
// ever appointed for. One that cannot be read is an error, never none: none
// opens the project to every personal agent.
func (s Store) Appointment(d core.Project) (a Appointment, ok bool, err error) {
	if d.IsZero() {
		return a, false, nil
	}
	ok, err = readJSON(s.P.appointmentPath(d), &a)
	return a, ok, err
}

// Appointments reads the records of the projects of the Hub directory hub, by
// project: those that ended too.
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
		if !ent.IsDir() {
			continue // the keeper's locks
		}
		var a Appointment
		if ok, err := readJSON(filepath.Join(base, ent.Name(), "appointment.json"), &a); err != nil {
			return nil, err
		} else if ok {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b Appointment) int { return strings.Compare(a.Project.Name, b.Project.Name) })
	return out, nil
}

// PutAppointment records a. The caller holds LockEpicLifecycle, under which
// every command that the record permits or refuses reads it again.
func (s Store) PutAppointment(a Appointment) error {
	if a.Project.IsZero() || a.Began.At.IsZero() || a.Began.Asked == "" {
		return errors.New("an appointment needs its project, when it began, and the user's words")
	}
	return writeJSON(s.P.appointmentPath(a.Project), a)
}

// The states of the last opening of a project's Coordinator.
const (
	// OpeningStarting: a tab was or is about to be asked for. One that stays so
	// after its keeper ended has an outcome nobody knows.
	OpeningStarting = "starting"
	// OpeningOpened: its agent was adopted.
	OpeningOpened = "opened"
	// OpeningPaused: a tab opened, or may have, and no agent came of it: none is
	// opened again until somebody sits down or the user appoints again.
	OpeningPaused = "paused"
	// OpeningRefused: it was given up before any tab, so the next entry has it
	// tried again, and so has the next personal agent of the Hub when no session
	// of the Hub was open.
	OpeningRefused = "refused"
)

// ProjectWant is an opening the user's own word asks for, whether or not an entry
// waits: it stands until an opening takes it up. Replace opens one though
// somebody holds the project, who then holds it no more.
type ProjectWant struct {
	At      time.Time   `json:"at"`
	By      core.Handle `json:"by"`
	Replace bool        `json:"replace,omitempty"`
}

// ProjectOpening is what corex last did to open a Coordinator in a project, and what
// it was asked to do next. A project with no record was never opened at.
type ProjectOpening struct {
	Project core.Project `json:"desk"`
	State   string       `json:"state,omitempty"`
	At      time.Time    `json:"at,omitzero"`
	// Covers is the last inbox entry a tab was asked for: none up to it opens
	// another. Refused is the last one an opening was given up for before any
	// tab.
	Covers  int64        `json:"covers,omitempty"`
	Refused int64        `json:"refused,omitempty"`
	Want    *ProjectWant `json:"want,omitempty"`
	// Harness, Model, and Effort are what it was started on, Server, Session,
	// and Block where, and Handle who came of it, or, while one is started in
	// the place of another (Replaces), whom the project is kept for.
	Harness core.Kind   `json:"harness,omitempty"`
	Model   string      `json:"model,omitempty"`
	Effort  string      `json:"effort,omitempty"`
	Server  string      `json:"server,omitempty"`
	Session string      `json:"session_id,omitempty"`
	Block   string      `json:"block,omitempty"`
	Handle  core.Handle `json:"handle,omitempty"`
	// Replaces is the agent it took the project from, which gets it back only when
	// nothing came of the opening.
	Replaces core.Handle `json:"replaces,omitempty"`
	// Reason names why a refused or paused one opened nothing, Detail says it
	// in a sentence, and Next is the command that helps, when one does.
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	Next   string `json:"next_action,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Takes reports whether the inbox entry seq may still open a Coordinator: each
// opens one at most once, and none does while the project is paused.
func (o ProjectOpening) Takes(seq int64) bool {
	return o.State != OpeningPaused && seq > max(o.Covers, o.Refused)
}

// UnderWay reports whether an agent is being started for the inbox entry seq.
func (o ProjectOpening) UnderWay(seq int64) bool {
	return o.State == OpeningStarting && seq <= o.Covers
}

func (p Paths) projectOpeningPath(d core.Project) string {
	return filepath.Join(p.projectDir(d), "opening.json")
}

// ProjectOpening reads the last opening in the project d; ok is false for none.
func (s Store) ProjectOpening(d core.Project) (o ProjectOpening, ok bool, err error) {
	if d.IsZero() {
		return o, false, nil
	}
	ok, err = readJSON(s.P.projectOpeningPath(d), &o)
	return o, ok, err
}

// UpdateProjectOpening changes the opening of the project d by change, which reports
// whether it did, and returns the record as it is then. Its lock is a leaf held
// for that alone.
func (s Store) UpdateProjectOpening(ctx context.Context, d core.Project, change func(*ProjectOpening) bool) (ProjectOpening, error) {
	if d.IsZero() {
		return ProjectOpening{}, errors.New("an opening needs its project")
	}
	unlock, err := fsutil.Flock(ctx, filepath.Join(s.P.projectDir(d), "opening.lock"))
	if err != nil {
		return ProjectOpening{}, err
	}
	defer unlock()
	o, _, err := s.ProjectOpening(d)
	if err != nil {
		return o, err
	}
	o.Project = d
	if !change(&o) {
		return o, nil
	}
	return o, writeJSON(s.P.projectOpeningPath(d), o)
}

// TaskTaker is who the result of the task Seq goes to in the place of its
// sender (hub take --request): a project, by its name, or else a personal agent. By
// took it, on the user's words when it needed them.
type TaskTaker struct {
	Seq     int64       `json:"seq"`
	Project string      `json:"desk,omitempty"`
	Handle  core.Handle `json:"handle,omitempty"`
	// Seat is the seat that took the result over: channel:<id> for a
	// registered endpoint, which has no handle.
	Seat  core.Seat   `json:"seat,omitempty"`
	By    core.Handle `json:"by"`
	At    time.Time   `json:"at"`
	Asked string      `json:"asked,omitempty"`
}

func (p Paths) taskTakerPath(hub string, seq int64) string {
	return filepath.Join(p.Extensions(), "desks", hubDirHash(hub), "requests", strconv.FormatInt(seq, 10)+".json")
}

// TaskTaker reads who took over the result of the task seq of the Hub directory
// hub; ok is false while it is its sender's.
func (s Store) TaskTaker(hub string, seq int64) (t TaskTaker, ok bool, err error) {
	ok, err = readJSON(s.P.taskTakerPath(hub, seq), &t)
	return t, ok, err
}

// PutTaskTaker records t. The caller holds LockEpicLifecycle, under which a
// result is kept.
func (s Store) PutTaskTaker(hub string, t TaskTaker) error {
	if t.Seq == 0 || (t.Project == "") == (t.Handle == "") {
		return errors.New("the result of a task goes to one project or to one agent")
	}
	return writeJSON(s.P.taskTakerPath(hub, t.Seq), t)
}

func (p Paths) projectKeeperWakePath(hub string) string {
	return filepath.Join(p.Extensions(), "desks", hubDirHash(hub), "keeper-wake")
}

// WakeProjectKeeper records that a keeper of hub waits for its place, and is what
// ProjectKeeperWoken is until the next one does: a keeper that reads another value
// than its own gives its place up. The caller holds LockNextProjectKeeper. It is
// worth nothing once the keepers are gone, so it is not flushed.
func (s Store) WakeProjectKeeper(hub string) (mine string, err error) {
	path := s.P.projectKeeperWakePath(hub)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	mine = rand.Text()
	return mine, os.WriteFile(path, []byte(mine), 0o600)
}

// ProjectKeeperWoken is the last WakeProjectKeeper of hub.
func (s Store) ProjectKeeperWoken(hub string) (string, error) {
	b, err := os.ReadFile(s.P.projectKeeperWakePath(hub))
	return string(b), err
}

// LockProjectKeeper makes its holder the one keeper of the projects of the Hub
// directory hub.
func (s Store) LockProjectKeeper(ctx context.Context, hub string) (func(), error) {
	return fsutil.Flock(ctx, filepath.Join(s.P.Extensions(), "desks", hubDirHash(hub), "keeper.lock"))
}

// LockNextProjectKeeper makes its holder the one that waits to be the keeper of
// hub. It fails at once, with context.Canceled, when another waits already: that
// one looks at every record after this call, so nothing written before it is
// missed.
func (s Store) LockNextProjectKeeper(hub string) (func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the lock is taken at once or not at all
	return fsutil.Flock(ctx, filepath.Join(s.P.Extensions(), "desks", hubDirHash(hub), "keeper-next.lock"))
}
