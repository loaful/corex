package core

import "testing"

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

func TestIsUnsafeLineRune(t *testing.T) {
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
			if got := IsUnsafeLineRune(tc.r); got != tc.want {
				t.Fatalf("IsUnsafeLineRune(%U) = %v, want %v", tc.r, got, tc.want)
			}
		})
	}
}
