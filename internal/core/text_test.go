package core

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLineClean(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "empty", in: ""},
		{name: "ascii", in: "hello, world! 123"},
		{name: "unicode_and_marks", in: "café 日本語 \u200e\u200f"},
		{name: "invalid_utf8", in: "bad\xffutf8", wantErr: "is not valid UTF-8"},
		{name: "nul", in: "a\x00b", wantErr: "holds a control character (U+0000)"},
		{name: "tab", in: "a\tb", wantErr: "holds a control character (U+0009)"},
		{name: "newline", in: "a\nb", wantErr: "holds a control character (U+000A)"},
		{name: "cr", in: "a\rb", wantErr: "holds a control character (U+000D)"},
		{name: "ansi_escape", in: "a\x1b[31mb", wantErr: "holds a control character (U+001B)"},
		{name: "del", in: "a\x7fb", wantErr: "holds a control character (U+007F)"},
		{name: "c1_start", in: "a\u0080b", wantErr: "holds a control character (U+0080)"},
		{name: "c1_nel", in: "a\u0085b", wantErr: "holds a control character (U+0085)"},
		{name: "c1_end", in: "a\u009fb", wantErr: "holds a control character (U+009F)"},
		{name: "line_separator", in: "a\u2028b", wantErr: "holds a control character (U+2028)"},
		{name: "paragraph_separator", in: "a\u2029b", wantErr: "holds a control character (U+2029)"},
		{name: "bidi_lre", in: "a\u202ab", wantErr: "holds a bidi control (U+202A)"},
		{name: "bidi_rlo", in: "a\u202eb", wantErr: "holds a bidi control (U+202E)"},
		{name: "bidi_lri", in: "a\u2066b", wantErr: "holds a bidi control (U+2066)"},
		{name: "bidi_pdi", in: "a\u2069b", wantErr: "holds a bidi control (U+2069)"},
		{name: "zwsp", in: "a\u200bb", wantErr: "holds a zero-width character (U+200B)"},
		{name: "zwnj", in: "a\u200cb", wantErr: "holds a zero-width character (U+200C)"},
		{name: "zwj", in: "a\u200db", wantErr: "holds a zero-width character (U+200D)"},
		{name: "word_joiner", in: "a\u2060b", wantErr: "holds a zero-width character (U+2060)"},
		{name: "bom", in: "a\ufeffb", wantErr: "holds a zero-width character (U+FEFF)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := LineClean(tc.in)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("LineClean(%q) = %v, want nil", tc.in, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("LineClean(%q) = nil, want %q", tc.in, tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Fatalf("LineClean(%q) = %q, want %q", tc.in, err.Error(), tc.wantErr)
			}
		})
	}
}

func TestBodyClean(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "empty", in: ""},
		{name: "multiline_with_tabs", in: "line 1\n\tline 2\n"},
		{name: "zero_width_and_joiners", in: "a\u200b\u200c\u200d\u2060\ufeffb"},
		{name: "lrm_rlm", in: "a\u200e\u200fb"},
		{name: "line_and_paragraph_separators", in: "a\u2028b\u2029c"},
		{name: "invalid_utf8", in: "bad\xffutf8", wantErr: "is not valid UTF-8"},
		{name: "nul", in: "a\x00b", wantErr: "holds a control character (U+0000)"},
		{name: "bell", in: "a\x07b", wantErr: "holds a control character (U+0007)"},
		{name: "cr", in: "a\rb", wantErr: "holds a control character (U+000D)"},
		{name: "ansi_escape", in: "a\x1b[31mb", wantErr: "holds a control character (U+001B)"},
		{name: "del", in: "a\x7fb", wantErr: "holds a control character (U+007F)"},
		{name: "c1_start", in: "a\u0080b", wantErr: "holds a control character (U+0080)"},
		{name: "c1_nel", in: "a\u0085b", wantErr: "holds a control character (U+0085)"},
		{name: "c1_end", in: "a\u009fb", wantErr: "holds a control character (U+009F)"},
		{name: "bidi_lre", in: "a\u202ab", wantErr: "holds a bidi control (U+202A)"},
		{name: "bidi_rlo", in: "a\u202eb", wantErr: "holds a bidi control (U+202E)"},
		{name: "bidi_lri", in: "a\u2066b", wantErr: "holds a bidi control (U+2066)"},
		{name: "bidi_pdi", in: "a\u2069b", wantErr: "holds a bidi control (U+2069)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := BodyClean(tc.in)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("BodyClean(%q) = %v, want nil", tc.in, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("BodyClean(%q) = nil, want %q", tc.in, tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Fatalf("BodyClean(%q) = %q, want %q", tc.in, err.Error(), tc.wantErr)
			}
		})
	}
}

func TestHidesText(t *testing.T) {
	tests := []struct {
		name string
		r    rune
		want bool
	}{
		{name: "nul", r: 0x00, want: true},
		{name: "tab", r: '\t', want: true},
		{name: "newline", r: '\n', want: true},
		{name: "cr", r: '\r', want: true},
		{name: "esc", r: 0x1b, want: true},
		{name: "c0_end", r: 0x1f, want: true},
		{name: "space", r: ' ', want: false},
		{name: "letter", r: 'a', want: false},
		{name: "tilde", r: 0x7e, want: false},
		{name: "del", r: 0x7f, want: true},
		{name: "c1_start", r: 0x80, want: true},
		{name: "c1_nel", r: 0x85, want: true},
		{name: "c1_end", r: 0x9f, want: true},
		{name: "nbsp", r: 0xa0, want: false},
		{name: "zwsp", r: 0x200b, want: true},
		{name: "zwnj", r: 0x200c, want: true},
		{name: "zwj", r: 0x200d, want: true},
		{name: "lrm", r: 0x200e, want: false},
		{name: "rlm", r: 0x200f, want: false},
		{name: "line_sep", r: 0x2028, want: false},
		{name: "para_sep", r: 0x2029, want: false},
		{name: "bidi_lre", r: 0x202a, want: true},
		{name: "bidi_rlo", r: 0x202e, want: true},
		{name: "word_joiner", r: 0x2060, want: true},
		{name: "bidi_lri", r: 0x2066, want: true},
		{name: "bidi_pdi", r: 0x2069, want: true},
		{name: "bom", r: 0xfeff, want: true},
		{name: "accented", r: 'é', want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := HidesText(tc.r); got != tc.want {
				t.Fatalf("HidesText(%U) = %v, want %v", tc.r, got, tc.want)
			}
		})
	}
}

func TestIsPreviewStripRuneUnifiesMarksAndZeroWidth(t *testing.T) {
	for _, r := range []rune{0x00, '\n', 0x1b, 0x7f, 0x80, 0x9f, 0x200b, 0x200c, 0x200d, 0x200e, 0x200f, 0x061c, 0x202a, 0x202e, 0x2060, 0x2066, 0x2069, 0xfeff} {
		if !IsPreviewStripRune(r) {
			t.Errorf("IsPreviewStripRune(%U) = false, want true", r)
		}
	}
	for _, r := range []rune{' ', 'a', 'é', '中', 0x2028, 0x2029} {
		if IsPreviewStripRune(r) {
			t.Errorf("IsPreviewStripRune(%U) = true, want false", r)
		}
	}
}

func TestStripANSIAndSingleLinePreviews(t *testing.T) {
	if got := StripANSI("a\x1b[31mred\x1b[0m \x1b]0;title\x07ok"); got != "ared ok" {
		t.Fatalf("StripANSI = %q, want %q", got, "ared ok")
	}

	dirty := "  \x1b[32mhello\x1b[0m\u202e\u200e\u061c\n\tworld\u200b\u200f\ufeff  "
	if got, trunc := PreviewLine(dirty, 160); got != "hello world" || trunc {
		t.Fatalf("PreviewLine(dirty) = %q, %v; want %q, false", got, trunc, "hello world")
	}
	if got := SnippetLine(dirty, 160); got != "hello world" {
		t.Fatalf("SnippetLine(dirty) = %q, want %q", got, "hello world")
	}

	if got, trunc := PreviewLine("abc", 0); got != "" || trunc {
		t.Fatalf("PreviewLine(0) = %q, %v; want empty, false", got, trunc)
	}
	if got, trunc := PreviewLine("ab", 1); got != "…" || !trunc {
		t.Fatalf("PreviewLine(1) = %q, %v; want …, true", got, trunc)
	}
	over := strings.Repeat("中", 165)
	if got, trunc := PreviewLine(over, 160); !trunc || utf8.RuneCountInString(got) != 160 || !strings.HasSuffix(got, "…") {
		t.Fatalf("PreviewLine(over) = len=%d trunc=%v got=%q", utf8.RuneCountInString(got), trunc, got)
	}
	if got := SnippetLine(over, 160); utf8.RuneCountInString(got) != 160 || strings.HasSuffix(got, "…") {
		t.Fatalf("SnippetLine(over) = len=%d got=%q", utf8.RuneCountInString(got), got)
	}
}
