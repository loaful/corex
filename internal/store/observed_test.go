package store

import (
	"testing"
	"time"
)

// What corex saw raises a Slice as far as it shows and no further, and never
// changes the lead's record.
func TestObserveRaisesASliceAsFarAsTheEvidenceShows(t *testing.T) {
	since := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	const c, q, a = EvidenceCommit, EvidenceReviewRequest, EvidenceReviewAnswer
	for _, tc := range []struct {
		reported SliceStage
		seen     []EvidenceKind // one a minute, all of S1
		want     SliceStage
		by       int // the index in seen of what shows it, -1 for none
	}{
		{StageQueued, []EvidenceKind{c}, StageImplementing, 0},
		{StageQueued, []EvidenceKind{c, c}, StageImplementing, 0},
		{StageQueued, []EvidenceKind{c, q}, StageReview, 1},
		{StageQueued, []EvidenceKind{q}, StageReview, 0},
		{StageQueued, []EvidenceKind{c, q, c}, StageReview, 1},
		{StageQueued, []EvidenceKind{c, q, a}, StageReview, 1},
		{StageQueued, []EvidenceKind{c, q, a, c}, StageRework, 3},
		{StageQueued, []EvidenceKind{c, q, a, c, q}, StageRework, 3},
		{StageQueued, []EvidenceKind{a}, StageQueued, -1},
		{StageImplementing, []EvidenceKind{c, c}, StageImplementing, -1},
		{StageReview, []EvidenceKind{c}, StageReview, -1},
		{StageReview, []EvidenceKind{a, c}, StageRework, 1},
		{StageRework, []EvidenceKind{q, a, c}, StageRework, -1},
		{StageApproved, []EvidenceKind{q, a, c}, StageApproved, -1},
		{StageDone, []EvidenceKind{c, q, a, c}, StageDone, -1},
		{StageBlocked, []EvidenceKind{c, q}, StageBlocked, -1},
	} {
		p, _, err := DeriveProgress(ProgressInput{PlanComplete: true, Slices: []SliceProgress{
			{ID: "S1", Title: "one", Stage: tc.reported, Note: "the lead's words"}, {ID: "S2", Title: "two", Stage: StageQueued}}}, nil, since)
		if err != nil {
			t.Fatal(err)
		}
		var seen []SliceEvidence
		for i, k := range tc.seen {
			seen = append(seen, SliceEvidence{Evidence{Kind: k, Ref: string(rune('a' + i)), At: since.Add(time.Duration(i+1) * time.Minute)}, []string{"S1"}})
		}
		// The order they were read in is not the order they happened in.
		for i, j := 0, len(seen)-1; i < j; i, j = i+1, j-1 {
			seen[i], seen[j] = seen[j], seen[i]
		}
		o := Observe(&p, since, seen)
		s1 := o.Slices[0]
		if s1.Stage != tc.want || (s1.Evidence == nil) != (tc.by < 0) || o.Raised() != (tc.by >= 0) {
			t.Errorf("%s, then %v: %+v %+v, want %s", tc.reported, tc.seen, s1, s1.Evidence, tc.want)
			continue
		}
		if tc.by >= 0 && (s1.Reported != tc.reported || s1.Evidence.Ref != string(rune('a'+tc.by))) {
			t.Errorf("%s, then %v: shown by %+v and reported %s, want %d", tc.reported, tc.seen, s1.Evidence, s1.Reported, tc.by)
		}
		if o.Slices[1] != (ObservedSlice{ID: "S2", Title: "two", Stage: StageQueued}) || p.Slices[0].Stage != tc.reported {
			t.Errorf("%s, then %v: S2 is %+v, and the lead's S1 %+v", tc.reported, tc.seen, o.Slices[1], p.Slices[0])
		}
		if o.Percent == nil || *o.Percent != (stageWeight[tc.want]+1)/2 || o.TotalSlices != 2 || !o.UpdatedAt.Equal(since.Add(time.Duration(len(tc.seen))*time.Minute)) {
			t.Errorf("%s, then %v: %+v", tc.reported, tc.seen, o)
		}
	}
}

// Work of no known Slice is counted and raises none; with no record of the
// lead's there is no Slice to raise; and nothing seen is nothing to show.
func TestObserveCountsWhatItCannotPlace(t *testing.T) {
	since := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	seen := []SliceEvidence{{Evidence{Kind: EvidenceCommit, Ref: "c1", At: since.Add(time.Hour)}, nil}, {Evidence{Kind: EvidenceReviewRequest, Ref: "m1", At: since.Add(time.Minute)}, nil}}
	p, _, err := DeriveProgress(ProgressInput{Slices: []SliceProgress{{ID: "S1", Title: "one", Stage: StageQueued}}}, nil, since)
	if err != nil {
		t.Fatal(err)
	}
	for _, lead := range []*EpicProgress{&p, nil} {
		o := Observe(lead, since, seen)
		if o.Raised() || o.Percent != nil || o.Slices == nil || o.Activity != (ObservedActivity{Commits: 1, ReviewRequests: 1}) || !o.UpdatedAt.Equal(since.Add(time.Hour)) {
			t.Errorf("with the record %v: %+v", lead != nil, o)
		}
		if o := Observe(lead, since, nil); o != nil {
			t.Errorf("nothing seen: %+v", o)
		}
	}
}
