package store

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
)

// SliceStage is the closed set of stages a Slice passes through.
type SliceStage string

const (
	StageQueued       SliceStage = "queued"
	StageImplementing SliceStage = "implementing"
	StageReview       SliceStage = "review"
	StageRework       SliceStage = "rework"
	StageApproved     SliceStage = "approved"
	StageDone         SliceStage = "done"
	StageBlocked      SliceStage = "blocked"
)

// Bounds on declarative Slice progress snapshots.
const (
	MaxProgressSlices = 32
	MaxSliceTitle     = 120
	MaxSliceBranch    = 128
	MaxSliceNote      = 160
)

var progressIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// stageWeight maps each valid stage to its deterministic progress weight.
// Blocked carries weight 0 and is excluded from done_slices so a blocked
// Slice never inflates completion toward 100%.
var stageWeight = map[SliceStage]int{
	StageQueued:       0,
	StageImplementing: 30,
	StageReview:       75,
	StageRework:       85,
	StageApproved:     95,
	StageDone:         100,
	StageBlocked:      0,
}

// Stages names every stage, for a reader.
const Stages = "queued, implementing, review, rework, approved, done, blocked"

// ProgressInput is all a lead says of its Slices, whole; what follows from it
// (percent, the counts, the revision) DeriveProgress computes.
type ProgressInput struct {
	GoalID       string          `json:"goal_id,omitempty"`
	PlanComplete bool            `json:"plan_complete"`
	Slices       []SliceProgress `json:"slices"`
}

// SliceProgress is one Slice entry in a progress snapshot.
type SliceProgress struct {
	ID     string     `json:"id"`
	Title  string     `json:"title"`
	Stage  SliceStage `json:"stage"`
	Branch string     `json:"branch,omitempty"`
	Note   string     `json:"note,omitempty"`
}

// StageCounts holds the per-stage counts of a progress snapshot.
type StageCounts struct {
	Queued       int `json:"queued"`
	Implementing int `json:"implementing"`
	Review       int `json:"review"`
	Rework       int `json:"rework"`
	Approved     int `json:"approved"`
	Done         int `json:"done"`
	Blocked      int `json:"blocked"`
}

// EpicProgress is the validated, derived Slice progress snapshot stored in
// sessions/<session_id>/view.json (under schema v1, optional omitempty).
type EpicProgress struct {
	GoalID       string          `json:"goal_id,omitempty"`
	PlanComplete bool            `json:"plan_complete"`
	Slices       []SliceProgress `json:"slices"`
	TotalSlices  int             `json:"total_slices"`
	DoneSlices   int             `json:"done_slices"`
	Counts       StageCounts     `json:"counts"`
	Percent      *int            `json:"percent"`
	Revision     int             `json:"revision"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// NormalizeProgressInput validates every field of in and returns a normalized
// copy (trimmed single-line text, non-nil slices slice).
func NormalizeProgressInput(in ProgressInput) (ProgressInput, error) {
	if in.GoalID != "" {
		if err := core.LineClean(in.GoalID); err != nil {
			return ProgressInput{}, fmt.Errorf("goal_id %v", err)
		}
		if !progressIDRe.MatchString(in.GoalID) {
			return ProgressInput{}, fmt.Errorf("goal_id %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$", in.GoalID)
		}
	}
	if in.Slices == nil {
		return ProgressInput{}, errors.New("slices is required and must be a JSON array")
	}
	if len(in.Slices) > MaxProgressSlices {
		return ProgressInput{}, fmt.Errorf("slices has %d items, max %d", len(in.Slices), MaxProgressSlices)
	}
	norm := make([]SliceProgress, len(in.Slices))
	seen := make(map[string]bool, len(in.Slices))
	for i, s := range in.Slices {
		if err := core.LineClean(s.ID); err != nil {
			return ProgressInput{}, fmt.Errorf("slices[%d].id %v", i, err)
		}
		if !progressIDRe.MatchString(s.ID) {
			return ProgressInput{}, fmt.Errorf("slices[%d].id %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$", i, s.ID)
		}
		if seen[s.ID] {
			return ProgressInput{}, fmt.Errorf("duplicate slice id %q", s.ID)
		}
		seen[s.ID] = true

		if err := core.LineClean(s.Title); err != nil {
			return ProgressInput{}, fmt.Errorf("slices[%d].title %v", i, err)
		}
		title := strings.TrimSpace(s.Title)
		if title == "" {
			return ProgressInput{}, fmt.Errorf("slices[%d].title is required", i)
		}
		if utf8.RuneCountInString(title) > MaxSliceTitle {
			return ProgressInput{}, fmt.Errorf("slices[%d].title is longer than %d characters", i, MaxSliceTitle)
		}

		if err := core.LineClean(s.Branch); err != nil {
			return ProgressInput{}, fmt.Errorf("slices[%d].branch %v", i, err)
		}
		branch := strings.TrimSpace(s.Branch)
		if utf8.RuneCountInString(branch) > MaxSliceBranch {
			return ProgressInput{}, fmt.Errorf("slices[%d].branch is longer than %d characters", i, MaxSliceBranch)
		}

		if err := core.LineClean(s.Note); err != nil {
			return ProgressInput{}, fmt.Errorf("slices[%d].note %v", i, err)
		}
		note := strings.TrimSpace(s.Note)
		if utf8.RuneCountInString(note) > MaxSliceNote {
			return ProgressInput{}, fmt.Errorf("slices[%d].note is longer than %d characters", i, MaxSliceNote)
		}

		if _, ok := stageWeight[s.Stage]; !ok {
			return ProgressInput{}, fmt.Errorf("slices[%d].stage %q is not one of %s", i, s.Stage, Stages)
		}
		norm[i] = SliceProgress{
			ID:     s.ID,
			Title:  title,
			Stage:  s.Stage,
			Branch: branch,
			Note:   note,
		}
	}
	return ProgressInput{
		GoalID:       in.GoalID,
		PlanComplete: in.PlanComplete,
		Slices:       norm,
	}, nil
}

// DeriveProgress validates in and computes all derived fields deterministically
// from in and prev. An idempotent replay of identical normalized input keeps
// prev.Revision and prev.UpdatedAt and reports changed=false.
func DeriveProgress(in ProgressInput, prev *EpicProgress, now time.Time) (EpicProgress, bool, error) {
	norm, err := NormalizeProgressInput(in)
	if err != nil {
		return EpicProgress{}, false, err
	}
	done, counts, percent := derivedStages(norm)

	same := prev != nil &&
		prev.GoalID == norm.GoalID &&
		prev.PlanComplete == norm.PlanComplete &&
		slices.Equal(prev.Slices, norm.Slices)

	rev := 1
	updatedAt := now.UTC()
	changed := true
	if same {
		changed = false
		if prev.Revision > 0 {
			rev = prev.Revision
		}
		if !prev.UpdatedAt.IsZero() {
			updatedAt = prev.UpdatedAt
		}
	} else if prev != nil && prev.Revision > 0 {
		rev = prev.Revision + 1
	}

	return EpicProgress{
		GoalID:       norm.GoalID,
		PlanComplete: norm.PlanComplete,
		Slices:       norm.Slices,
		TotalSlices:  len(norm.Slices),
		DoneSlices:   done,
		Counts:       counts,
		Percent:      percent,
		Revision:     rev,
		UpdatedAt:    updatedAt,
	}, changed, nil
}

// derivedStages are the fields of a progress that its Slices' stages come to:
// how many are done, how many are at each stage, and the percent (nil while
// the plan is not complete, or has no Slice).
func derivedStages(norm ProgressInput) (done int, counts StageCounts, percent *int) {
	sum := 0
	for _, s := range norm.Slices {
		sum += stageWeight[s.Stage]
		switch s.Stage {
		case StageQueued:
			counts.Queued++
		case StageImplementing:
			counts.Implementing++
		case StageReview:
			counts.Review++
		case StageRework:
			counts.Rework++
		case StageApproved:
			counts.Approved++
		case StageDone:
			counts.Done++
		case StageBlocked:
			counts.Blocked++
		}
	}
	if norm.PlanComplete && len(norm.Slices) > 0 {
		n := len(norm.Slices)
		// Rounded arithmetic mean (half-up) in exact integer arithmetic.
		p := (2*sum + n) / (2 * n)
		percent = &p
	}
	return counts.Done, counts, percent
}

// ProgressChange is what a lead says of its Slices in one report: it names the
// ones that changed, and Apply keeps the others as they were recorded.
type ProgressChange struct {
	// Replace starts from nothing: the Slices named are all there are, and
	// nothing that was recorded of them is kept.
	Replace bool
	Slices  []SliceChange
	Drop    []string // the Slices that are no part of the plan any more
	GoalID  *string
	// PlanComplete says whether the Slices recorded are the whole plan; nil
	// keeps what was recorded, true for a first record.
	PlanComplete *bool
}

// SliceChange is a report on one Slice; a nil field keeps what was recorded.
type SliceChange struct {
	ID     string
	Stage  *SliceStage
	Title  *string
	Branch *string
	Note   *string
}

// IsZero reports whether c says nothing.
func (c ProgressChange) IsZero() bool {
	return !c.Replace && len(c.Slices) == 0 && len(c.Drop) == 0 && c.GoalID == nil && c.PlanComplete == nil
}

// slice is c's entry for the Slice id, added when there is none.
func (c *ProgressChange) slice(id string) *SliceChange {
	for i := range c.Slices {
		if c.Slices[i].ID == id {
			return &c.Slices[i]
		}
	}
	c.Slices = append(c.Slices, SliceChange{ID: id})
	return &c.Slices[len(c.Slices)-1]
}

// AddStage adds a report ID=STAGE[:TITLE].
func (c *ProgressChange) AddStage(s string) error {
	id, rest, ok := strings.Cut(s, "=")
	if !ok || id == "" || rest == "" {
		return fmt.Errorf("%q is not ID=STAGE[:TITLE], such as S1=review or \"S2=queued:Read the file\"", s)
	}
	stage, title, hasTitle := strings.Cut(rest, ":")
	if _, ok := stageWeight[SliceStage(stage)]; !ok {
		return fmt.Errorf("%q: the stage %q is not one of %s", s, stage, Stages)
	}
	d := c.slice(id)
	if d.Stage != nil {
		return fmt.Errorf("the Slice %s is named twice", id)
	}
	st := SliceStage(stage)
	d.Stage = &st
	if title = strings.TrimSpace(title); hasTitle && title != "" {
		d.Title = &title
	}
	return nil
}

// AddBranch adds a report ID=BRANCH, and AddNote one ID=NOTE; an empty value
// clears what was recorded.
func (c *ProgressChange) AddBranch(s string) error {
	return c.addText(s, "BRANCH", func(d *SliceChange, v string) { d.Branch = &v })
}

func (c *ProgressChange) AddNote(s string) error {
	return c.addText(s, "NOTE", func(d *SliceChange, v string) { d.Note = &v })
}

func (c *ProgressChange) addText(s, what string, set func(*SliceChange, string)) error {
	id, v, ok := strings.Cut(s, "=")
	if !ok || id == "" {
		return fmt.Errorf("%q is not ID=%s", s, what)
	}
	set(c.slice(id), strings.TrimSpace(v))
	return nil
}

// Apply is the progress prev becomes under c, validated. A Slice that is new
// takes its id for a title until it is given one, and untitled names it.
func (c ProgressChange) Apply(prev *EpicProgress) (in ProgressInput, untitled []string, err error) {
	in = ProgressInput{PlanComplete: true, Slices: []SliceProgress{}}
	if c.Replace && len(c.Slices) == 0 {
		return in, nil, errors.New("a report that replaces what is recorded names every Slice")
	}
	if prev != nil && !c.Replace {
		in = ProgressInput{GoalID: prev.GoalID, PlanComplete: prev.PlanComplete, Slices: slices.Clone(prev.Slices)}
	}
	if c.GoalID != nil {
		in.GoalID = *c.GoalID
	}
	if c.PlanComplete != nil {
		in.PlanComplete = *c.PlanComplete
	}
	known := func() string {
		var ids []string
		for _, s := range in.Slices {
			ids = append(ids, s.ID)
		}
		return cmp.Or(strings.Join(ids, ", "), "none")
	}
	at := func(id string) int {
		return slices.IndexFunc(in.Slices, func(s SliceProgress) bool { return s.ID == id })
	}
	for _, id := range c.Drop {
		i := at(id)
		if i < 0 {
			return in, nil, fmt.Errorf("no Slice %q is recorded; there are: %s", id, known())
		}
		in.Slices = slices.Delete(in.Slices, i, i+1)
	}
	for _, d := range c.Slices {
		i := at(d.ID)
		if i < 0 {
			if d.Stage == nil {
				return in, nil, fmt.Errorf("the Slice %q is new: give its stage too, %s=STAGE:TITLE; there are: %s", d.ID, d.ID, known())
			}
			i = len(in.Slices)
			in.Slices = append(in.Slices, SliceProgress{ID: d.ID, Title: d.ID})
			if d.Title == nil {
				untitled = append(untitled, d.ID)
			}
		}
		s := &in.Slices[i]
		if d.Stage != nil {
			s.Stage = *d.Stage
		}
		for _, f := range []struct {
			to *string
			v  *string
		}{{&s.Title, d.Title}, {&s.Branch, d.Branch}, {&s.Note, d.Note}} {
			if f.v != nil {
				*f.to = *f.v
			}
		}
	}
	in, err = NormalizeProgressInput(in)
	return in, untitled, err
}

// InHand is the Slice being worked on: the first being implemented or reworked,
// else the first in review; nil when there is none.
func (p *EpicProgress) InHand() *SliceProgress {
	if p == nil {
		return nil
	}
	for _, stages := range [][]SliceStage{{StageImplementing, StageRework}, {StageReview, StageApproved}} {
		for i := range p.Slices {
			if slices.Contains(stages, p.Slices[i].Stage) {
				return &p.Slices[i]
			}
		}
	}
	return nil
}
