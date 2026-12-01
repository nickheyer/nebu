// Package speech holds what the gateway knows of speaking: how text is cleaned and cut into segments, which model
// families speak, and what each takes.
package speech

import (
	"strings"
	"unicode"
)

// How wide segments may be, in columns, a wide rune such as a Han character counting two
type SplitOptions struct {
	// The first segment, kept short so audio starts early
	First int
	// Every later one, long enough for a sentence to keep its melody
	Max int
}

const (
	defaultFirst = 80
	defaultMax   = 240
	// A sentence narrower than this joins the next rather than stand alone, since a model given two words speaks them badly
	tiny = 12
	// The narrowest clause the first segment is cut down to
	minClause = 20
	// How far back an open bracket still holds a cut off, the longest a sound or a pronunciation runs
	bracketSpan = 48
)

func (o SplitOptions) withDefaults() SplitOptions {
	if o.Max <= 0 {
		o.Max = defaultMax
	}
	if o.First <= 0 {
		o.First = defaultFirst
	}
	o.First = min(o.First, o.Max)
	return o
}

// Words that end in a period without ending a sentence, lowercase, without the period
var abbreviations = map[string]bool{
	"mr": true, "mrs": true, "ms": true, "dr": true, "prof": true, "sr": true, "jr": true, "st": true, "mt": true, "vs": true,
	"etc": true, "e.g": true, "i.e": true, "eg": true, "ie": true, "fig": true, "inc": true, "ltd": true, "co": true, "corp": true,
	"gen": true, "col": true, "lt": true, "sgt": true, "capt": true, "rev": true, "hon": true, "gov": true, "sen": true, "rep": true,
	"dept": true, "univ": true, "approx": true, "vol": true, "pp": true, "cf": true, "al": true, "a.m": true, "p.m": true,
	"u.s": true, "u.k": true, "u.n": true, "jan": true, "feb": true, "aug": true, "sept": true, "oct": true, "nov": true, "dec": true,
}

func terminator(r rune) bool {
	switch r {
	case '.', '!', '?', '…', '。', '！', '？', '．', '।', '॥', '؟', '۔', '։', '።':
		return true
	}
	return false
}

// Whether a terminator ends its sentence with nothing after it, as scripts written without spaces use them
func wideTerminator(r rune) bool {
	switch r {
	case '。', '！', '？', '．':
		return true
	}
	return false
}

func closer(r rune) bool {
	switch r {
	case '"', '\'', ')', ']', '}', '»', '”', '’', '」', '』', '）', '】', '》':
		return true
	}
	return false
}

func clauseMark(r rune) bool {
	switch r {
	case ',', ';', ':', '，', '、', '；', '：', '—', '–':
		return true
	}
	return false
}

func wide(r rune) bool {
	return r >= 0x1100 && (unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) || r >= 0x3000 && r <= 0x303F || r >= 0xFF00 && r <= 0xFFEF)
}

func width(r rune) int {
	if wide(r) {
		return 2
	}
	return 1
}

// How much room a text takes as segments are measured: a column a character, two for the wide ones of scripts
// written without spaces, which say about as much each as two letters do
func Columns(text string) int {
	n := 0
	for _, r := range text {
		n += width(r)
	}
	return n
}

// Whether the period at i ends no sentence: one after an abbreviation, an initial, or a number that opens a line
func falsePeriod(r []rune, i int) bool {
	start := i
	for start > 0 && !unicode.IsSpace(r[start-1]) && r[start-1] != '(' && r[start-1] != '"' && r[start-1] != '“' {
		start--
	}
	word := r[start:i]
	if len(word) == 0 {
		return false
	}
	if len(word) == 1 && unicode.IsUpper(word[0]) {
		return true
	}
	if abbreviations[strings.ToLower(string(word))] {
		return true
	}
	digits := true
	for _, c := range word {
		digits = digits && unicode.IsDigit(c)
	}
	if !digits {
		return false
	}
	// A number is a list's label when nothing but space sits between it and the line's start
	for j := start - 1; j >= 0; j-- {
		if r[j] == '\n' {
			return true
		}
		if !unicode.IsSpace(r[j]) {
			return false
		}
	}
	return true
}

// Where the text may be cut
type cuts struct {
	// Just past each sentence, with the width of the text before it
	sentences []cut
	clauses   []cut
	spaces    []cut
	// The width of everything scanned
	width int
}

type cut struct{ at, width int }

// Finds the cuts of text. Unless the text is final, a sentence counts only once what follows it has begun to arrive,
// since a period at the very end may yet turn out to sit inside a number or a name
func scan(r []rune, final bool) cuts {
	var c cuts
	bracket := -1
	for i := 0; i < len(r); i++ {
		ch := r[i]
		c.width += width(ch)
		switch {
		case ch == '[':
			bracket = i
		case ch == ']':
			bracket = -1
		}
		if bracket >= 0 && i-bracket > bracketSpan {
			bracket = -1
		}
		if bracket >= 0 {
			continue
		}
		switch {
		case ch == '\n':
			c.sentences = append(c.sentences, cut{i + 1, c.width})
		case terminator(ch):
			end := i + 1
			for end < len(r) && (terminator(r[end]) || closer(r[end])) {
				end++
			}
			var w int
			for _, x := range r[i+1 : end] {
				w += width(x)
			}
			atEnd := end == len(r)
			switch {
			case atEnd && !final:
			case wideTerminator(ch), atEnd, unicode.IsSpace(r[end]):
				if ch == '.' && end == i+1 && falsePeriod(r, i) && !atEnd {
					break
				}
				c.width += w
				c.sentences = append(c.sentences, cut{end, c.width})
				i = end - 1
			}
		case clauseMark(ch):
			if wide(ch) || i+1 < len(r) && unicode.IsSpace(r[i+1]) {
				c.clauses = append(c.clauses, cut{i + 1, c.width})
			}
		case unicode.IsSpace(ch):
			c.spaces = append(c.spaces, cut{i, c.width - 1})
		}
	}
	return c
}

// The last cut no wider than limit and no narrower than least, zero when there is none
func last(list []cut, least, limit int) int {
	at := 0
	for _, c := range list {
		if c.width > limit {
			break
		}
		if c.width >= least {
			at = c.at
		}
	}
	return at
}

// The first cut no narrower than least and no wider than limit, zero when there is none
func earliest(list []cut, least, limit int) int {
	for _, c := range list {
		if c.width > limit {
			break
		}
		if c.width >= least {
			return c.at
		}
	}
	return 0
}

// Where the next segment of the text ends, zero when more text must arrive before that is known
func next(r []rune, o SplitOptions, first, final bool) int {
	limit := o.Max
	if first {
		limit = o.First
	}
	c := scan(r, final)
	// Everything left, when it fits and nothing more is coming
	if final && c.width <= limit {
		return len(r)
	}
	// Whole sentences, as many as fit
	if at := last(c.sentences, tiny, limit); at > 0 {
		return at
	}
	over := c.width > limit
	// A sentence too short to stand alone does so anyway once the next is known not to fit beside it
	if over {
		if at := last(c.sentences, 1, limit); at > 0 {
			return at
		}
	}
	// A first sentence too wide for the first segment gives up a clause, so audio still starts early, and one with no
	// clause to give is said whole
	if first && over {
		if at := last(c.clauses, minClause, limit); at > 0 {
			return at
		}
		if at := earliest(c.sentences, 1, o.Max); at > 0 {
			return at
		}
	}
	if c.width <= o.Max {
		if final {
			return len(r)
		}
		return 0
	}
	// A sentence wider than any segment is cut where it pauses, else between words, else by width alone
	if at := last(c.clauses, o.Max/4, o.Max); at > 0 {
		return at
	}
	if at := last(c.spaces, o.Max/4, o.Max); at > 0 {
		return at
	}
	w := 0
	for i, ch := range r {
		if w += width(ch); w > o.Max {
			return max(i, 1)
		}
	}
	return len(r)
}

// Cuts text into segments a speech model takes one at a time, each a run of whole sentences where they fit
func Split(text string, o SplitOptions) []string {
	s := NewSplitter(o)
	s.pending = []rune(text)
	return s.take(true)
}

// Cuts text that arrives in pieces, answering each segment once it is certain where it ends
type Splitter struct {
	o       SplitOptions
	pending []rune
	wrote   bool
}

// A splitter for text arriving as it is written. Sentences that arrive together are joined up to the width, and one
// that arrives alone is answered as soon as it is complete
func NewSplitter(o SplitOptions) *Splitter { return &Splitter{o: o.withDefaults()} }

func (s *Splitter) Write(text string) []string {
	s.pending = append(s.pending, []rune(text)...)
	return s.take(false)
}

// Answers what is left as the last segments
func (s *Splitter) Flush() []string { return s.take(true) }

func (s *Splitter) take(final bool) []string {
	var out []string
	for {
		start := 0
		for start < len(s.pending) && unicode.IsSpace(s.pending[start]) {
			start++
		}
		s.pending = s.pending[start:]
		if len(s.pending) == 0 {
			break
		}
		at := next(s.pending, s.o, !s.wrote, final)
		if at == 0 {
			break
		}
		if seg := oneLine(s.pending[:at]); hasWords(seg) {
			out = append(out, seg)
			s.wrote = true
		}
		s.pending = s.pending[at:]
	}
	// The slice moves to the front so a long answer does not hold every rune it ever held
	s.pending = append([]rune(nil), s.pending...)
	return out
}

// A segment on one line: runs of space as one space, and a line break after a word as the full stop it stood for, so a
// heading or a list item joined to what follows is still said as its own phrase
func oneLine(r []rune) string {
	var b strings.Builder
	var prev rune
	gap, broke := false, false
	for _, ch := range r {
		if unicode.IsSpace(ch) {
			gap, broke = true, broke || ch == '\n'
			continue
		}
		if gap && b.Len() > 0 {
			if broke && (unicode.IsLetter(prev) || unicode.IsDigit(prev)) {
				if wide(prev) {
					b.WriteRune('。')
				} else {
					b.WriteByte('.')
				}
			}
			if !wide(prev) || !wide(ch) {
				b.WriteByte(' ')
			}
		}
		gap, broke = false, false
		b.WriteRune(ch)
		prev = ch
	}
	return b.String()
}

// Whether a segment holds anything to say, a letter or a digit
func hasWords(seg string) bool {
	for _, r := range seg {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// The words of a text that were said when a share of its audio had played, cut back to a whole word: what someone
// who interrupted had heard
func Heard(text string, share float64) string {
	if share <= 0 {
		return ""
	}
	if share >= 1 {
		return text
	}
	r := []rune(text)
	total := 0
	for _, ch := range r {
		total += width(ch)
	}
	limit, w, cut := int(float64(total)*share), 0, 0
	for i, ch := range r {
		if w += width(ch); w > limit {
			break
		}
		// A word ends at a space, and a script written without them ends one at every character
		if unicode.IsSpace(ch) || wide(ch) || i == len(r)-1 {
			cut = i + 1
		}
	}
	return strings.TrimSpace(string(r[:cut]))
}
