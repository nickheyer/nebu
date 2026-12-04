package speech

import (
	"regexp"
	"strings"
)

// One rewrite of the text
type rewrite struct {
	re   *regexp.Regexp
	with string
}

// What is taken out of an answer before it is spoken, in order: reasoning, tool calls, control tokens, code, display
// math, and then markup down to the words it marked. The same steps the chat page takes in speakable.
var rewrites = []rewrite{
	{regexp.MustCompile(`(?is)<think>.*?(</think>|\z)`), " "},
	{regexp.MustCompile(`(?is)<tool_call>.*?(</tool_call>|\z)`), " "},
	{regexp.MustCompile(`(?is)<tool_response>.*?(</tool_response>|\z)`), " "},
	{regexp.MustCompile(`(?is)<function_call>.*?(</function_call>|\z)`), " "},
	{regexp.MustCompile(`<\|[^|>]*\|>`), " "},
	{regexp.MustCompile("(?ms)^[ \\t]*```.*?(^[ \\t]*```[^\\n]*|\\z)"), " "},
	{regexp.MustCompile(`(?ms)^[ \t]*~~~.*?(^[ \t]*~~~[^\n]*|\z)`), " "},
	{regexp.MustCompile(`(?s)\$\$.*?\$\$`), " "},
	{regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`), "$1"},
	{regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`), "$1"},
	{regexp.MustCompile(`(?i)</?[a-z][^>]*>`), " "},
	{regexp.MustCompile("`([^`\\n]*)`"), "$1"},
	{regexp.MustCompile(`(?m)^[ \t]*\|?[ \t:|-]*-[ \t:|-]*\|[ \t:|-]*$`), ""},
	{regexp.MustCompile(`(?m)^[ \t]*([-*_][ \t]*){3,}$`), ""},
	{regexp.MustCompile(`(?m)^[ \t]*(#{1,6}|>+|[-*+])[ \t]+`), ""},
	{regexp.MustCompile(`(?m)^[ \t]*\|[ \t]*|[ \t]*\|[ \t]*$`), ""},
	{regexp.MustCompile(`[ \t]*\|[ \t]*`), ", "},
	{regexp.MustCompile(`\*\*(\S[^\n]*?\S|\S)\*\*`), "$1"},
	{regexp.MustCompile(`__(\S[^\n]*?\S|\S)__`), "$1"},
	{regexp.MustCompile(`~~(\S[^\n]*?\S|\S)~~`), "$1"},
	{regexp.MustCompile(`\*(\S[^\n]*?\S|\S)\*`), "$1"},
	{regexp.MustCompile(`[ \t]+`), " "},
	{regexp.MustCompile(`\n\s*\n+`), "\n"},
}

// The words of a markdown answer as they should be said, without its reasoning, code, tables' rules and markup
func Speakable(md string) string {
	for _, r := range rewrites {
		md = r.re.ReplaceAllString(md, r.with)
	}
	return strings.TrimSpace(md)
}

// Marks a cut may leave half of, which no voice should read: those that vanish and those that leave a gap
var (
	strayMarks = regexp.MustCompile("\\*\\*|__|~~|`+")
	strayWords = regexp.MustCompile(`(^|[ \t])[*#]+([ \t]|$)`)
	spaces     = regexp.MustCompile(`[ \t]+`)
)

// Tags that hide everything up to their close
var hiding = []string{"think", "tool_call", "tool_response", "function_call"}

// Cleans an answer that arrives in pieces, answering the words that are safe to say so far: never part of a block
// that may yet turn out to be code or reasoning, and never half a link
type Cleaner struct {
	raw  string
	done int
}

// Takes the next piece and answers the cleaned text it completes, ending in a space or a line break so that pieces join
func (c *Cleaner) Write(piece string) string {
	c.raw += piece
	return c.emit(c.safe())
}

// Answers what is left, a block still open said to its end as Speakable says it
func (c *Cleaner) Flush() string { return c.emit(len(c.raw)) }

func (c *Cleaner) emit(to int) string {
	if to <= c.done {
		return ""
	}
	chunk := c.raw[c.done:to]
	c.done = to
	// Nothing before a settled cut is read again
	c.raw, c.done = c.raw[c.done:], 0
	said := strayWords.ReplaceAllString(strayMarks.ReplaceAllString(Speakable(chunk), ""), " ")
	said = strings.TrimSpace(spaces.ReplaceAllString(said, " "))
	if said == "" {
		return ""
	}
	if strings.HasSuffix(chunk, "\n") {
		return said + "\n"
	}
	return said + " "
}

// How far the text is settled: the end of the last whole line outside any open block, or the last sentence end of
// the line being written when nothing on it is left half open
func (c *Cleaner) safe() int {
	text := c.raw
	fence, math, hidden := "", false, ""
	settled, at := c.done, c.done
	for at < len(text) {
		nl := strings.IndexByte(text[at:], '\n')
		whole := nl >= 0
		end := len(text)
		if whole {
			end = at + nl + 1
		}
		line := text[at:end]
		lead := strings.TrimLeft(line, " \t")
		switch {
		case fence != "":
			if whole && strings.HasPrefix(lead, fence) {
				fence = ""
				settled = end
			}
			at = end
			continue
		case strings.HasPrefix(lead, "```"), strings.HasPrefix(lead, "~~~"):
			fence = lead[:3]
			at = end
			continue
		case !whole && (strings.HasPrefix("```", lead) || strings.HasPrefix("~~~", lead)) && lead != "":
			// A line that may yet open a block
			return settled
		}
		// Tags that hide their body and display math may open and close anywhere in a line. Their contents are blanked
		// in a copy of the line, so no sentence end inside one is taken for a place to cut
		open := false
		shown := []byte(line)
		from := 0
		blank := func(to int) {
			for k := from; k < to; k++ {
				if shown[k] != '\n' {
					shown[k] = ' '
				}
			}
		}
		for i := 0; i < len(line); {
			rest := line[i:]
			switch {
			case hidden != "":
				j := indexFold(rest, "</"+hidden+">")
				if j < 0 {
					blank(len(line))
					i, open = len(line), true
					continue
				}
				i += j + len(hidden) + 3
				blank(i)
				hidden = ""
			case math:
				j := strings.Index(rest, "$$")
				if j < 0 {
					blank(len(line))
					i, open = len(line), true
					continue
				}
				math = false
				i += j + 2
				blank(i)
			case strings.HasPrefix(rest, "$$"):
				math = true
				from = i
				i += 2
			case rest[0] == '<':
				if tag := hides(rest); tag != "" {
					hidden = tag
					from = i
					i += len(tag) + 2
					continue
				}
				i++
			default:
				i++
			}
		}
		if hidden != "" || math || open {
			at = end
			continue
		}
		if whole {
			settled, at = end, end
			continue
		}
		// The line being written is settled up to its last sentence end with nothing left open before it
		if cut := sentenceEnd(string(shown)); cut > 0 {
			settled = at + cut
		}
		at = end
	}
	return settled
}

// The index of sub in s, ignoring ASCII case, -1 when absent.
func indexFold(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

// The tag a text opens with when it is one that hides its body, empty otherwise
func hides(s string) string {
	lower := strings.ToLower(s[:min(len(s), 20)])
	for _, tag := range hiding {
		if strings.HasPrefix(lower, "<"+tag+">") {
			return tag
		}
	}
	return ""
}

// Just past the last sentence of an unfinished line that ends in space and leaves no code span, link, tag or
// emphasis half open, zero when there is none
func sentenceEnd(line string) int {
	// A tag or a control token that has opened and not closed holds everything after it back
	if lt := strings.LastIndexByte(line, '<'); lt >= 0 && !strings.Contains(line[lt:], ">") {
		line = line[:lt]
	}
	best := 0
	for i := 0; i+1 < len(line); i++ {
		switch line[i] {
		case '.', '!', '?', ':', ';', ',':
		default:
			continue
		}
		if line[i+1] != ' ' && line[i+1] != '\t' {
			continue
		}
		if head := line[:i+1]; balanced(head) {
			best = i + 2
		}
	}
	return best
}

// Whether nothing in the text is left half open: a code span, a link, a bracket, or a run of emphasis
func balanced(s string) bool {
	if strings.Count(s, "`")%2 != 0 || strings.Count(s, "[") > strings.Count(s, "]") || strings.Count(s, "(") > strings.Count(s, ")") {
		return false
	}
	for _, mark := range []string{"**", "__", "~~"} {
		if strings.Count(s, mark)%2 != 0 {
			return false
		}
	}
	return (strings.Count(s, "*")-2*strings.Count(s, "**"))%2 == 0
}
