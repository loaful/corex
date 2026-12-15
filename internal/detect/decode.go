package detect

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sgrColor is a pointer-free encoding of an SGR foreground or background
// colour. The zero value represents the default (unset) colour.
type sgrColor uint32

const (
	colorKindShift = 24
	colorKindANSI  = 1 << colorKindShift
	colorKind256   = 2 << colorKindShift
	colorKindRGB   = 3 << colorKindShift
	colorKindMask  = 0xff << colorKindShift
)

func makeColorANSI(code uint8) sgrColor {
	return colorKindANSI | sgrColor(code)
}

func makeColor256(idx uint8) sgrColor {
	return colorKind256 | sgrColor(idx)
}

func makeColorRGB(r, g, b uint8) sgrColor {
	return colorKindRGB | sgrColor(r)<<16 | sgrColor(g)<<8 | sgrColor(b)
}

// String formats c in canonical `;` form ("31", "5;8", "2;r;g;b"), or "" when unset.
func (c sgrColor) String() string {
	switch c & colorKindMask {
	case colorKindANSI:
		return strconv.Itoa(int(c & 0xff))
	case colorKind256:
		return "5;" + strconv.Itoa(int(c&0xff))
	case colorKindRGB:
		r := (c >> 16) & 0xff
		g := (c >> 8) & 0xff
		b := c & 0xff
		return "2;" + strconv.Itoa(int(r)) + ";" + strconv.Itoa(int(g)) + ";" + strconv.Itoa(int(b))
	default:
		return ""
	}
}

// parseSGRColor parses a canonical SGR colour string ("31", "90", "5;8", "2;r;g;b").
func parseSGRColor(s string) (sgrColor, bool) {
	if head, rest, ok := strings.Cut(s, ";"); ok {
		switch head {
		case "5":
			if n, ok := parseUint8(rest); ok {
				return makeColor256(n), true
			}
		case "2":
			rStr, rest, ok := strings.Cut(rest, ";")
			if !ok {
				return 0, false
			}
			gStr, bStr, ok := strings.Cut(rest, ";")
			if !ok {
				return 0, false
			}
			r, ok1 := parseUint8(rStr)
			g, ok2 := parseUint8(gStr)
			b, ok3 := parseUint8(bStr)
			if ok1 && ok2 && ok3 {
				return makeColorRGB(r, g, b), true
			}
		}
		return 0, false
	}
	if len(s) == 2 && (s[0] == '3' || s[0] == '4' || s[0] == '9') && s[1] >= '0' && s[1] <= '7' {
		return makeColorANSI((s[0]-'0')*10 + (s[1] - '0')), true
	}
	if len(s) == 3 && s[0] == '1' && s[1] == '0' && s[2] >= '0' && s[2] <= '7' {
		return makeColorANSI(100 + (s[2] - '0')), true
	}
	return 0, false
}

func parseUint8(s string) (uint8, bool) {
	if len(s) == 0 {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > 255 {
			return 0, false
		}
	}
	return uint8(n), true
}

// cell is one decoded character and the SGR attributes the recognizers read.
type cell struct {
	ch      rune
	fg      sgrColor
	bg      sgrColor
	dim     bool
	reverse bool
}

// line is one row of decoded cells.
type line []cell

func (l line) text() string {
	var b strings.Builder
	b.Grow(len(l))
	for _, c := range l {
		b.WriteRune(c.ch)
	}
	return b.String()
}

// Bounds keep a malformed or hostile capture from costing more than a pane.
const (
	maxAdvance     = 512   // one cursor-forward move, in columns
	maxColumn      = 4096  // the widest row kept
	maxLines       = 10000 // rows kept, the newest
	maxStringSq    = 1 << 16
	maxInitSlabCap = 32768 // cap initial slab capacity for huge captures
)

type rowSpan struct {
	start int
	end   int
}

// decode reads a VT capture (`rex capture --format=vt`) into styled rows. It
// is not a terminal emulator: it keeps SGR dim, reverse and the foreground
// and background colours (both `;` and `:` parameter forms), turns a cursor
// forward (CUF) into spaces, honours erase in line (EL), and moves a bare CR
// to column 0 without erasing the row. OSC, DCS, PM and APC strings are
// consumed whole, so an OSC 8 hyperlink leaves only its display text. Every
// other escape sequence and control character is dropped.
func decode(vt string) []line {
	if vt == "" {
		return nil
	}
	slabCap := min(len(vt)/2+64, maxInitSlabCap)
	var spansBuf [128]rowSpan
	d := decoder{
		slab:  make([]cell, 0, slabCap),
		spans: spansBuf[:0],
	}
	for i := 0; i < len(vt); {
		b := vt[i]
		if b < utf8.RuneSelf {
			switch {
			case b == 0x1b:
				i = d.escape(vt, i)
			case b == '\n':
				d.newline()
				i++
			case b == '\r':
				d.col = 0
				i++
			case b == '\t':
				d.advance(8 - d.col%8)
				i++
			case b < 0x20 || b == 0x7f:
				i++
			default:
				d.put(rune(b))
				i++
			}
			continue
		}
		ch, size := utf8.DecodeRuneInString(vt[i:])
		i += size
		if !unicode.IsControl(ch) {
			d.put(ch)
		}
	}
	if len(d.slab) > d.rowStart {
		d.spans = append(d.spans, rowSpan{start: d.rowStart, end: len(d.slab)})
	}
	if len(d.spans) == 0 {
		return nil
	}
	lines := make([]line, len(d.spans))
	for i, sp := range d.spans {
		if sp.start < sp.end {
			lines[i] = d.slab[sp.start:sp.end:sp.end]
		}
	}
	return lines
}

type decoder struct {
	slab     []cell
	spans    []rowSpan
	rowStart int
	col      int
	pen      cell
}

func (d *decoder) newline() {
	d.spans = append(d.spans, rowSpan{start: d.rowStart, end: len(d.slab)})
	if len(d.spans) > maxLines {
		d.spans = d.spans[len(d.spans)-maxLines:]
	}
	d.rowStart = len(d.slab)
	d.col = 0
}

func (d *decoder) put(ch rune) {
	if d.col >= maxColumn {
		return
	}
	c := d.pen
	c.ch = ch
	curLen := len(d.slab) - d.rowStart
	if d.col < curLen {
		d.slab[d.rowStart+d.col] = c
	} else {
		for curLen < d.col {
			d.slab = append(d.slab, cell{ch: ' '})
			curLen++
		}
		d.slab = append(d.slab, c)
	}
	d.col++
}

// advance moves the cursor n columns right; a move past the row's end
// draws unstyled spaces, as a capture's gaps between words are drawn.
func (d *decoder) advance(n int) {
	d.col = min(d.col+n, maxColumn)
	curLen := len(d.slab) - d.rowStart
	for curLen < d.col {
		d.slab = append(d.slab, cell{ch: ' '})
		curLen++
	}
}

// escape consumes the escape sequence starting at vt[i] (ESC) and returns
// the byte index immediately following the sequence.
func (d *decoder) escape(vt string, i int) int {
	if i+1 >= len(vt) {
		return len(vt)
	}
	switch vt[i+1] {
	case '[':
		j := i + 2
		start := j
		for ; j < len(vt); j++ {
			if vt[j] >= 0x40 && vt[j] <= 0x7e {
				break
			}
		}
		if j >= len(vt) {
			return len(vt)
		}
		d.csi(vt[start:j], vt[j])
		return j + 1
	case ']':
		return skipString(vt, i+2, true)
	case 'P', '^', '_', 'X':
		return skipString(vt, i+2, false)
	}
	// nF escapes (ESC ( B and the like): intermediates, then one final rune.
	j := i + 1
	for j < len(vt) && vt[j] >= 0x20 && vt[j] <= 0x2f {
		j++
	}
	if j >= len(vt) {
		return len(vt)
	}
	_, size := utf8.DecodeRuneInString(vt[j:])
	return j + size
}

// skipString consumes a control string from vt[j] up to its terminator, ST
// (ESC \), or BEL when bel is true (OSC), returning the next byte index. An
// unterminated string runs to the end of the capture, bounded by maxStringSq.
func skipString(vt string, j int, bel bool) int {
	limit := min(len(vt), j+maxStringSq)
	for ; j < limit; j++ {
		switch {
		case bel && vt[j] == 0x07:
			return j + 1
		case vt[j] == 0x1b && j+1 < len(vt) && vt[j+1] == '\\':
			return j + 2
		}
	}
	return j
}

func (d *decoder) csi(params string, final byte) {
	switch final {
	case 'm':
		sgr(params, &d.pen)
	case 'C':
		d.advance(cufCount(params))
	case 'K':
		d.eraseInLine(params)
	}
}

func (d *decoder) eraseInLine(params string) {
	switch params {
	case "", "0":
		if d.rowStart+d.col < len(d.slab) {
			d.slab = d.slab[:d.rowStart+d.col]
		}
	case "1":
		cur := d.slab[d.rowStart:]
		for i := 0; i <= d.col && i < len(cur); i++ {
			cur[i] = cell{ch: ' '}
		}
	case "2":
		d.slab = d.slab[:d.rowStart]
	}
}

// cufCount parses CSI Ps C's column advance (ECMA-48 default 1, 0 -> 1;
// private or multi-parameter sequences -> 0), bounded by maxAdvance.
func cufCount(params string) int {
	if params == "" {
		return 1
	}
	n := 0
	for i := 0; i < len(params); i++ {
		c := params[i]
		if c < '0' || c > '9' {
			return 0
		}
		n = min(n*10+int(c-'0'), maxAdvance)
	}
	return max(n, 1)
}

// sgr applies one SGR sequence to pen. Colours are kept as compact sgrColor
// values whichever parameter form (`;` or `:`) the capture used.
func sgr(params string, pen *cell) {
	if params == "" {
		pen.dim, pen.reverse, pen.fg, pen.bg = false, false, 0, 0
		return
	}
	rest := params
	hasMore := true
	for hasMore {
		var code string
		code, rest, hasMore = strings.Cut(rest, ";")
		if head, sub, ok := strings.Cut(code, ":"); ok {
			// ITU T.416 sub-parameters: 38:5:n, 38:2:[cs]:r:g:b, 4:3 and so on.
			if head == "38" || head == "48" {
				colour := parseColonColor(sub)
				if head == "38" {
					pen.fg = colour
				} else {
					pen.bg = colour
				}
			}
			continue
		}
		switch {
		case code == "0" || code == "":
			pen.dim, pen.reverse, pen.fg, pen.bg = false, false, 0, 0
		case code == "2":
			pen.dim = true
		case code == "22":
			pen.dim = false
		case code == "7":
			pen.reverse = true
		case code == "27":
			pen.reverse = false
		case code == "39":
			pen.fg = 0
		case code == "49":
			pen.bg = 0
		case code == "38" || code == "48":
			var colour sgrColor
			if hasMore {
				mode, afterMode, moreAfterMode := strings.Cut(rest, ";")
				switch mode {
				case "5":
					rest, hasMore = afterMode, moreAfterMode
					if hasMore {
						var idxStr string
						idxStr, rest, hasMore = strings.Cut(rest, ";")
						if n, ok := parseUint8(idxStr); ok {
							colour = makeColor256(n)
						}
					}
				case "2":
					rest, hasMore = afterMode, moreAfterMode
					var rStr, gStr, bStr string
					have := 0
					if hasMore {
						rStr, rest, hasMore = strings.Cut(rest, ";")
						have++
					}
					if hasMore {
						gStr, rest, hasMore = strings.Cut(rest, ";")
						have++
					}
					if hasMore {
						bStr, rest, hasMore = strings.Cut(rest, ";")
						have++
					}
					if have == 3 {
						r, ok1 := parseUint8(rStr)
						g, ok2 := parseUint8(gStr)
						b, ok3 := parseUint8(bStr)
						if ok1 && ok2 && ok3 {
							colour = makeColorRGB(r, g, b)
						}
					}
				}
			}
			if code == "38" {
				pen.fg = colour
			} else {
				pen.bg = colour
			}
		case len(code) == 2 && (code[0] == '3' || code[0] == '9') && code[1] >= '0' && code[1] <= '7':
			pen.fg = makeColorANSI((code[0]-'0')*10 + (code[1] - '0'))
		case len(code) == 2 && code[0] == '4' && code[1] >= '0' && code[1] <= '7':
			pen.bg = makeColorANSI(40 + (code[1] - '0'))
		case len(code) == 3 && code[0] == '1' && code[1] == '0' && code[2] >= '0' && code[2] <= '7':
			pen.bg = makeColorANSI(100 + (code[2] - '0'))
		}
	}
}

func parseColonColor(sub string) sgrColor {
	mode, rest, ok := strings.Cut(sub, ":")
	if !ok {
		return 0
	}
	switch mode {
	case "5":
		idxStr, _, _ := strings.Cut(rest, ":")
		if n, ok := parseUint8(idxStr); ok {
			return makeColor256(n)
		}
	case "2":
		var a, b, c string
		count := 1
		for {
			tok, next, more := strings.Cut(rest, ":")
			a, b, c = b, c, tok
			count++
			if !more {
				break
			}
			rest = next
		}
		if count >= 4 {
			r, ok1 := parseUint8(a)
			g, ok2 := parseUint8(b)
			bl, ok3 := parseUint8(c)
			if ok1 && ok2 && ok3 {
				return makeColorRGB(r, g, bl)
			}
		}
	}
	return 0
}

func writePlainLine(b *strings.Builder, l line) {
	space := false
	for _, c := range l {
		r := c.ch
		if r < utf8.RuneSelf {
			if r == ' ' || (r >= '\t' && r <= '\r') {
				if !space {
					b.WriteByte(' ')
					space = true
				}
				continue
			}
			b.WriteByte(byte(r))
			space = false
			continue
		}
		if unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		b.WriteRune(r)
		space = false
	}
}

// plainLines builds the decoded rows as text in one `\n`-joined buffer, each
// run of whitespace collapsed into one space (a capture draws the gaps between
// words as cursor moves), returning per-row slices into that single buffer and
// the joined whole string.
func plainLines(lines []line) ([]string, string) {
	if len(lines) == 0 {
		return nil, ""
	}
	est := len(lines)
	for _, l := range lines {
		est += len(l)
	}
	var b strings.Builder
	b.Grow(est)
	var endsBuf [128]int
	var ends []int
	if len(lines) <= len(endsBuf) {
		ends = endsBuf[:len(lines)]
	} else {
		ends = make([]int, len(lines))
	}
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		writePlainLine(&b, l)
		ends[i] = b.Len()
	}
	whole := b.String()
	out := make([]string, len(lines))
	start := 0
	for i, end := range ends {
		out[i] = whole[start:end]
		start = end + 1
	}
	return out, whole
}

// PlainText is a capture's display text, one row per line, escape sequences
// dropped and whitespace runs joined. It is for display (report excerpts),
// never for a decision.
func PlainText(vt string) string {
	lines := decode(vt)
	if len(lines) == 0 {
		return ""
	}
	est := len(lines)
	for _, l := range lines {
		est += len(l)
	}
	var b strings.Builder
	b.Grow(est)
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		writePlainLine(&b, l)
	}
	return b.String()
}
