package detect

import (
	"path/filepath"
	"strings"
	"testing"
)

type corpusCase struct {
	name string
	kind string
	in   Input
}

func loadCorpus(tb testing.TB) []corpusCase {
	tb.Helper()
	fixtures := readManifest(tb, filepath.Join("testdata", "fixtures.toml"))
	var cases []corpusCase
	for _, f := range fixtures {
		if f.VT == "" {
			continue
		}
		in := Input{
			Status: Status{
				State: f.Status["state"],
				Kind:  f.Status["kind"],
				Msg:   f.Status["msg"],
				App:   f.Status["app"],
			},
			Captured: true,
			VT:       fixture(tb, strings.TrimSuffix(f.VT, ".ansi")),
		}
		cases = append(cases, corpusCase{
			name: f.Harness + "/" + f.State,
			kind: f.Harness,
			in:   in,
		})
	}
	if len(cases) == 0 {
		tb.Fatal("no .ansi fixtures found in manifest")
	}
	return cases
}

func BenchmarkEvaluateCorpus(b *testing.B) {
	cases := loadCorpus(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, tc := range cases {
			v, err := Evaluate(tc.kind, tc.in)
			if err != nil {
				b.Fatal(err)
			}
			_ = v
		}
	}
}

func BenchmarkPlainTextCorpus(b *testing.B) {
	cases := loadCorpus(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, tc := range cases {
			_ = PlainText(tc.in.VT)
		}
	}
}

// TestEvaluateAllocBudget guards against regressions toward the pre-slab
// baseline (~165 KB/capture and ~496 allocs/capture across the .ansi corpus).
func TestEvaluateAllocBudget(t *testing.T) {
	cases := loadCorpus(t)
	runOnce := func() {
		for _, tc := range cases {
			v, err := Evaluate(tc.kind, tc.in)
			if err != nil {
				t.Fatal(err)
			}
			_ = v
		}
	}

	const (
		maxAllocsPerCapture = 40
		maxBytesPerCapture  = 75 * 1024
	)

	allocsPerCorpus := testing.AllocsPerRun(5, runOnce)
	allocsPerCapture := allocsPerCorpus / float64(len(cases))
	if allocsPerCapture > maxAllocsPerCapture {
		t.Errorf("Evaluate averaged %.1f allocs/capture (%.0f across %d fixtures), want <= %d",
			allocsPerCapture, allocsPerCorpus, len(cases), maxAllocsPerCapture)
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			runOnce()
		}
	})
	bytesPerCapture := res.AllocedBytesPerOp() / int64(len(cases))
	if bytesPerCapture > maxBytesPerCapture {
		t.Errorf("Evaluate averaged %d B/capture (%d B across %d fixtures), want <= %d B",
			bytesPerCapture, res.AllocedBytesPerOp(), len(cases), maxBytesPerCapture)
	}
}
