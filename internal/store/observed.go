package store

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// EvidenceKind is what corex can see of a Slice's work by itself.
type EvidenceKind string

const (
	EvidenceCommit        EvidenceKind = "commit"
	EvidenceReviewRequest EvidenceKind = "review_request"
	EvidenceReviewAnswer  EvidenceKind = "review_answer"
)

// Evidence is one thing corex saw: a commit (Ref is its SHA) or a message
// (Ref is its id).
type Evidence struct {
	Kind EvidenceKind `json:"kind"`
	Ref  string       `json:"ref"`
	At   time.Time    `json:"at"`
}

// SliceEvidence is Evidence with the ids of the Slices it is of; none when
// nothing says which.
type SliceEvidence struct {
	Evidence
	Slices []string
}

// ObservedProgress is how far an Epic's Slices got by what corex saw since
// the lead last recorded its progress. It is corex's reading and stands beside
// the lead's (EpicProgress), which it never changes. Its derived fields are
// those of EpicProgress, so a reader can take the one in place of the other.
type ObservedProgress struct {
	PlanComplete bool            `json:"plan_complete"`
	Slices       []ObservedSlice `json:"slices"`
	TotalSlices  int             `json:"total_slices"`
	DoneSlices   int             `json:"done_slices"`
	Counts       StageCounts     `json:"counts"`
	Percent      *int            `json:"percent"`
	// Since is when the lead last recorded its progress (for one that never
	// did, when the Epic opened), and UpdatedAt when the newest of Activity was.
	Since     time.Time `json:"since"`
	UpdatedAt time.Time `json:"updated_at"`
	// Activity counts all that corex saw since, that of no known Slice included.
	Activity ObservedActivity `json:"activity"`
}

// ObservedSlice is a Slice of the lead's plan at the stage corex sees it at.
// Reported and Evidence are set on one that is further than the lead said:
// what it said, and what shows the rest.
type ObservedSlice struct {
	ID       string     `json:"id"`
	Title    string     `json:"title"`
	Stage    SliceStage `json:"stage"`
	Reported SliceStage `json:"reported,omitempty"`
	Evidence *Evidence  `json:"evidence,omitempty"`
}

// ObservedActivity is how much corex saw, by kind.
type ObservedActivity struct {
	Commits        int `json:"commits"`
	ReviewRequests int `json:"review_requests"`
	ReviewAnswers  int `json:"review_answers"`
}

// Raised reports whether some Slice is further than the lead said.
func (o *ObservedProgress) Raised() bool {
	return o != nil && slices.ContainsFunc(o.Slices, func(s ObservedSlice) bool { return s.Reported != "" })
}

// Observe reads seen, what happened after since, on top of the lead's record p
// (nil for none); nil when nothing did.
func Observe(p *EpicProgress, since time.Time, seen []SliceEvidence) *ObservedProgress {
	if len(seen) == 0 {
		return nil
	}
	seen = slices.Clone(seen)
	slices.SortStableFunc(seen, func(a, b SliceEvidence) int { return a.At.Compare(b.At) })
	out := &ObservedProgress{Slices: []ObservedSlice{}, Since: since, UpdatedAt: seen[len(seen)-1].At}
	for _, e := range seen {
		switch e.Kind {
		case EvidenceCommit:
			out.Activity.Commits++
		case EvidenceReviewRequest:
			out.Activity.ReviewRequests++
		case EvidenceReviewAnswer:
			out.Activity.ReviewAnswers++
		}
	}
	if p == nil {
		var ids []string
		for _, e := range seen {
			for _, id := range e.Slices {
				if id != "" && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		if len(ids) == 0 {
			return out
		}
		slices.SortFunc(ids, compareSliceID)
		in := ProgressInput{PlanComplete: false, Slices: make([]SliceProgress, 0, len(ids))}
		for _, id := range ids {
			s := SliceProgress{ID: id, Title: id, Stage: StageQueued}
			stage, by := observedStage(s, seen)
			s.Stage = stage
			in.Slices = append(in.Slices, s)
			out.Slices = append(out.Slices, ObservedSlice{ID: id, Title: id, Stage: stage, Evidence: by})
		}
		out.PlanComplete, out.TotalSlices = false, len(in.Slices)
		out.DoneSlices, out.Counts, out.Percent = derivedStages(in)
		return out
	}
	in := ProgressInput{PlanComplete: p.PlanComplete, Slices: slices.Clone(p.Slices)}
	for i := range in.Slices {
		s := &in.Slices[i]
		o := ObservedSlice{ID: s.ID, Title: s.Title, Stage: s.Stage}
		if stage, by := observedStage(*s, seen); by != nil {
			o.Stage, o.Reported, o.Evidence, s.Stage = stage, s.Stage, by, stage
		}
		out.Slices = append(out.Slices, o)
	}
	out.PlanComplete, out.TotalSlices = p.PlanComplete, len(in.Slices)
	out.DoneSlices, out.Counts, out.Percent = derivedStages(in)
	return out
}

// observedStage is how far seen, oldest first, shows s, and what shows it; nil
// when no further than the lead said. A commit shows work begun, a request to a
// reviewer shows a review, and a commit after the reviewer answered shows
// rework. Nothing corex sees shows a Slice approved or done, or a blocked one
// free again: that is the lead's to say.
func observedStage(s SliceProgress, seen []SliceEvidence) (stage SliceStage, by *Evidence) {
	stage = s.Stage
	switch stage {
	case StageApproved, StageDone, StageBlocked:
		return stage, nil
	}
	answered := false
	for _, e := range seen {
		if !slices.Contains(e.Slices, s.ID) {
			continue
		}
		next := stage
		switch e.Kind {
		case EvidenceCommit:
			next = StageImplementing
			if answered {
				next = StageRework
			}
		case EvidenceReviewRequest:
			next, answered = StageReview, false
		case EvidenceReviewAnswer:
			answered = true
		}
		if stageWeight[next] > stageWeight[stage] {
			stage, by = next, &e.Evidence
		}
	}
	return stage, by
}

// compareSliceID orders Slice IDs naturally by numeric suffix (S1, S2, ..., S10)
// and then lexicographically.
func compareSliceID(a, b string) int {
	an, aok := sliceIDNumber(a)
	bn, bok := sliceIDNumber(b)
	if aok && bok {
		if c := cmp.Compare(an, bn); c != 0 {
			return c
		}
	}
	return cmp.Compare(a, b)
}

func sliceIDNumber(id string) (int, bool) {
	s := strings.TrimPrefix(strings.TrimPrefix(id, "S"), "s")
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}
