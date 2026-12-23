package speech

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestMetadataKeepsModelLanguageNames(t *testing.T) {
	meta := Metadata(map[string]string{"model_type": "qwen3_tts", "talker_config.codec_language_id.english": "2050", "talker_config.codec_language_id.french": "2061"})
	if !slices.Equal(LanguagesOf(meta), []string{"english", "french"}) {
		t.Fatalf("language metadata: %v", meta)
	}
}

func TestSplit(t *testing.T) {
	long := strings.Repeat("word ", 70)
	cases := []struct {
		name string
		text string
		o    SplitOptions
		want []string
	}{
		{"nothing", "", SplitOptions{}, nil},
		{"only marks", " ... \n — ", SplitOptions{}, nil},
		{"one sentence", "Hello there.", SplitOptions{}, []string{"Hello there."}},
		{"no terminator", "Hello there", SplitOptions{}, []string{"Hello there"}},
		{"a short first, the rest joined", "Hello there. This is the second sentence. And this is the third one.", SplitOptions{First: 20, Max: 100},
			[]string{"Hello there.", "This is the second sentence. And this is the third one."}},
		{"sentences joined up to the width", "One two three four. Five six seven eight. Nine ten eleven twelve. Thirteen fourteen.", SplitOptions{First: 45, Max: 45},
			[]string{"One two three four. Five six seven eight.", "Nine ten eleven twelve. Thirteen fourteen."}},
		{"a tiny sentence joins the next", "Yes. That is exactly what I meant to say.", SplitOptions{First: 80},
			[]string{"Yes. That is exactly what I meant to say."}},
		{"numbers", "Pi is 3.14159 and e is 2.718. Both are irrational.", SplitOptions{First: 30, Max: 60},
			[]string{"Pi is 3.14159 and e is 2.718.", "Both are irrational."}},
		{"abbreviations", "Dr. Smith met Mr. Jones at 5 p.m. on St. James Street. They talked for hours about it.", SplitOptions{First: 60, Max: 60},
			[]string{"Dr. Smith met Mr. Jones at 5 p.m. on St. James Street.", "They talked for hours about it."}},
		{"initials", "The author J. K. Rowling wrote it. Everyone knows that by now.", SplitOptions{First: 40, Max: 40},
			[]string{"The author J. K. Rowling wrote it.", "Everyone knows that by now."}},
		{"names with dots", "Go to nebu.app or example.com today. It is free for everyone.", SplitOptions{First: 40, Max: 40},
			[]string{"Go to nebu.app or example.com today.", "It is free for everyone."}},
		{"quotes stay with their sentence", `She said "Stop right there!" Then she left the room.`, SplitOptions{First: 30, Max: 60},
			[]string{`She said "Stop right there!"`, "Then she left the room."}},
		{"runs of marks", "Really?! Yes... I think so. Are you sure about that?", SplitOptions{First: 14, Max: 30},
			[]string{"Really?!", "Yes... I think so.", "Are you sure about that?"}},
		{"a short sentence stands alone when the next will not fit beside it", "No. This one is much too wide to sit beside it.", SplitOptions{First: 30, Max: 45},
			[]string{"No.", "This one is much too wide to sit beside it."}},
		{"line breaks end sentences", "A first line without a mark\nA second line without one", SplitOptions{First: 40, Max: 40},
			[]string{"A first line without a mark", "A second line without one"}},
		{"a list's numbers are not sentences", "Steps:\n1. Open the door wide.\n2. Walk through it now.", SplitOptions{First: 30, Max: 30},
			[]string{"Steps: 1. Open the door wide.", "2. Walk through it now."}},
		{"a line break after a word is a stop", "Shopping\nmilk\neggs and bread", SplitOptions{}, []string{"Shopping. milk. eggs and bread"}},
		{"runs of space are one", "Too   many \t spaces.   Here.", SplitOptions{}, []string{"Too many spaces. Here."}},
		{"sounds are never cut", "That is funny. [laughter] I did not expect it. [B EY1 S] is how it is said.", SplitOptions{First: 20, Max: 46},
			[]string{"That is funny.", "[laughter] I did not expect it.", "[B EY1 S] is how it is said."}},
		{"a wide first sentence gives up a clause", "When the long sentence finally begins, it goes on and on without any stop until the very end of it all. Then a short one.", SplitOptions{First: 50, Max: 200},
			[]string{"When the long sentence finally begins,", "it goes on and on without any stop until the very end of it all. Then a short one."}},
		{"a wide first sentence with no clause is said whole", "This sentence has no pause anywhere inside of it and runs past the first width easily. Next.", SplitOptions{First: 40, Max: 200},
			[]string{"This sentence has no pause anywhere inside of it and runs past the first width easily.", "Next."}},
		{"chinese", "你好，世界。今天天气很好！我们出去走走吧？好的。", SplitOptions{First: 14, Max: 30},
			[]string{"你好，世界。", "今天天气很好！我们出去走走吧？", "好的。"}},
		{"japanese without spaces", "こんにちは。元気ですか。", SplitOptions{First: 12, Max: 12}, []string{"こんにちは。", "元気ですか。"}},
		{"hindi", "नमस्ते दुनिया। आप कैसे हैं? मैं ठीक हूँ।", SplitOptions{First: 16, Max: 30}, []string{"नमस्ते दुनिया।", "आप कैसे हैं? मैं ठीक हूँ।"}},
	}
	for _, c := range cases {
		if got := Split(c.text, c.o); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}

	// A sentence wider than any segment is cut between words, never inside one, and nothing is lost
	got := Split(long, SplitOptions{First: 80, Max: 100})
	if len(got) < 4 {
		t.Fatalf("350 columns in %d segments", len(got))
	}
	for _, seg := range got {
		if len(seg) > 100 || strings.HasPrefix(seg, "ord") || !strings.HasSuffix(seg, "word") {
			t.Fatalf("segment %q", seg)
		}
	}
	if joined := strings.Join(got, " "); joined != strings.TrimSpace(long) {
		t.Fatalf("the segments say %d bytes of %d", len(joined), len(long))
	}
	// One with no spaces at all is cut by width
	unbroken := Split(strings.Repeat("字", 300), SplitOptions{First: 50, Max: 100})
	if len(unbroken) != 6 || strings.Join(unbroken, "") != strings.Repeat("字", 300) {
		t.Fatalf("300 wide runes in %d segments", len(unbroken))
	}
	for _, seg := range unbroken {
		if len([]rune(seg)) != 50 {
			t.Fatalf("a segment of %d runes", len([]rune(seg)))
		}
	}
}

func feed(s *Splitter, text string, size int) [][]string {
	var out [][]string
	r := []rune(text)
	for at := 0; at < len(r); at += size {
		out = append(out, s.Write(string(r[at:min(at+size, len(r))])))
	}
	return append(out, s.Flush())
}

func flat(steps [][]string) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s...)
	}
	return out
}

func TestSplitterStreams(t *testing.T) {
	text := "Sure. The answer is 3.5 liters, give or take. Dr. Lee checked it twice! Anything else"
	want := []string{"Sure. The answer is 3.5 liters, give or take.", "Dr. Lee checked it twice!", "Anything else"}
	for _, size := range []int{1, 2, 3, 7, 1000} {
		steps := feed(NewSplitter(SplitOptions{}), text, size)
		if size == 1000 {
			// Everything at once joins what fits
			if got := flat(steps); !slices.Equal(got, []string{"Sure. The answer is 3.5 liters, give or take. Dr. Lee checked it twice!", "Anything else"}) {
				t.Fatalf("at once: %q", got)
			}
			continue
		}
		if got := flat(steps); !slices.Equal(got, want) {
			t.Fatalf("in pieces of %d: %q", size, got)
		}
	}

	// A sentence is answered once the next has begun, not before: its period might have been a decimal point
	s := NewSplitter(SplitOptions{})
	if got := s.Write("The total comes to 3."); got != nil {
		t.Fatalf("answered %q before the sentence was known to have ended", got)
	}
	if got := s.Write("5 dollars. "); !slices.Equal(got, []string{"The total comes to 3.5 dollars."}) {
		t.Fatalf("got %q", got)
	}
	if got := s.Flush(); got != nil {
		t.Fatalf("flush gave %q", got)
	}

	// The first segment of a long opening is its first clause, as soon as the text has outrun the first width
	s = NewSplitter(SplitOptions{First: 40, Max: 200})
	var first, rest []string
	early := 0
	for i, word := range strings.SplitAfter("Well, as far as I can tell from here, the engine is still running and nothing looks wrong at all", " ") {
		got := s.Write(word)
		if first == nil && got != nil {
			first, early = got, i
			continue
		}
		rest = append(rest, got...)
	}
	rest = append(rest, s.Flush()...)
	if !slices.Equal(first, []string{"Well, as far as I can tell from here,"}) || early > 10 {
		t.Fatalf("first segment %q after %d words", first, early)
	}
	if !slices.Equal(rest, []string{"the engine is still running and nothing looks wrong at all"}) {
		t.Fatalf("rest %q", rest)
	}

	// Text with no end in sight is cut once it is wider than a segment
	s = NewSplitter(SplitOptions{First: 30, Max: 60})
	var got []string
	for range 40 {
		got = append(got, s.Write("word ")...)
	}
	if len(got) < 2 {
		t.Fatalf("200 columns without a period answered %d segments before the end", len(got))
	}
	for _, seg := range got {
		if len(seg) > 60 {
			t.Fatalf("segment of %d columns", len(seg))
		}
	}
}

func TestSpeakable(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "Hello there.", "Hello there."},
		{"reasoning", "<think>Let me see.\nHmm.</think>The answer is four.", "The answer is four."},
		{"reasoning never closed", "Before. <think>still thinking", "Before."},
		{"tool calls", "On it. <tool_call>{\"name\":\"x\"}</tool_call> Done.", "On it. Done."},
		{"control tokens", "<|im_start|>Hi<|im_end|>", "Hi"},
		{"code blocks", "Run this:\n```sh\nls -la\n```\nThen look.", "Run this:\nThen look."},
		{"code block never closed", "Run this:\n```sh\nls -la", "Run this:"},
		{"tilde blocks", "A\n~~~\ncode\n~~~\nB", "A\nB"},
		{"display math", "So $$x^2 + y^2 = z^2$$ holds.", "So holds."},
		{"images and links", "See ![the chart](a.png) and [the docs](https://x.y/z).", "See the chart and the docs."},
		{"html", "A<br/>B <b>bold</b>", "A B bold"},
		{"inline code", "Call `run()` twice.", "Call run() twice."},
		{"headings quotes bullets", "# Title\n> quoted\n- one\n* two\n+ three", "Title\nquoted\none\ntwo\nthree"},
		{"rules", "Above\n\n---\n\nBelow", "Above\nBelow"},
		{"emphasis", "This is **very** important, *really* and __truly__ ~~not~~ so.", "This is very important, really and truly not so."},
		{"a lone star stays", "2 * 3 is 6", "2 * 3 is 6"},
		{"tables", "| Name | Age |\n|---|---|\n| Ann | 30 |", "Name, Age\nAnn, 30"},
		{"blank lines", "One.\n\n\n\nTwo.", "One.\nTwo."},
		{"spaces", "  a \t  b  ", "a b"},
	}
	for _, c := range cases {
		if got := Speakable(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func clean(pieces ...string) (string, []string) {
	var c Cleaner
	var steps []string
	for _, p := range pieces {
		steps = append(steps, c.Write(p))
	}
	steps = append(steps, c.Flush())
	return strings.Join(steps, ""), steps
}

func TestCleaner(t *testing.T) {
	// Whatever the pieces, the words come out once and in order
	answer := "<think>The user wants a list.\nI will give one.</think>Here you go. It has **three** parts:\n\n1. Open `main.go`, then save.\n2. See [the guide](https://example.com/a.b) for more. It helps!\n\n```go\nfunc main() {}\n```\n\nThat is all | really. Bye"
	want := "Here you go. It has three parts:\n1. Open main.go, then save.\n2. See the guide for more. It helps!\nThat is all, really. Bye "
	for _, size := range []int{1, 2, 3, 5, 11, 40, len(answer)} {
		var pieces []string
		for at := 0; at < len(answer); at += size {
			pieces = append(pieces, answer[at:min(at+size, len(answer))])
		}
		if got, _ := clean(pieces...); got != want {
			t.Fatalf("in pieces of %d:\n got %q\nwant %q", size, got, want)
		}
	}

	// Reasoning that opens and closes on one line holds sentences of its own, and none of them is a place to cut:
	// the words after such a cut would have lost the tag that hides them
	oneLine := "Right. <think>The user wants a greeting. Keep it short. It costs $$5. Fine.</think>Hello there, friend. With math $$a. b$$ too. And <THINK>more. of it.</Think> done. "
	for size := 1; size <= len(oneLine); size++ {
		var pieces []string
		for at := 0; at < len(oneLine); at += size {
			pieces = append(pieces, oneLine[at:min(at+size, len(oneLine))])
		}
		if got, _ := clean(pieces...); got != "Right. Hello there, friend. With math too. And done. " {
			t.Fatalf("in pieces of %d: %q", size, got)
		}
	}

	// Nothing of a block is said while it may still be code or reasoning
	var c Cleaner
	for _, piece := range []string{"Sure. ", "<think>", "secret. words. ", "more. "} {
		if got := c.Write(piece); strings.Contains(got, "secret") || strings.Contains(got, "more") {
			t.Fatalf("said %q from inside reasoning", got)
		}
	}
	if got := c.Write("</think>Out loud. "); got != "Out loud. " {
		t.Fatalf("after reasoning closed: %q", got)
	}
	c = Cleaner{}
	if got := c.Write("Look: ``"); strings.Contains(got, "`") {
		t.Fatalf("said %q of a fence being opened", got)
	}
	if got := c.Write("`\nrm -rf /. Really. \n"); got != "" {
		t.Fatalf("said %q from inside code", got)
	}
	if got := c.Write("```\nSafe now. "); got != "Safe now. " {
		t.Fatalf("after the fence closed: %q", got)
	}

	// A sentence is said as soon as it ends, without waiting for its line
	c = Cleaner{}
	if got := c.Write("First one. Second"); got != "First one. " {
		t.Fatalf("got %q", got)
	}
	// But never half a link, a code span or an emphasis
	for _, open := range []string{"See [the docs. They", "Run `a. b", "This **is. very", "A (see. the", "Tag <b"} {
		c = Cleaner{}
		if got := c.Write(open); got != "" {
			t.Fatalf("%q said %q", open, got)
		}
	}
	// What is left open at the end is still said
	if got, _ := clean("Run `ls"); got != "Run ls " {
		t.Fatalf("flushed %q", got)
	}
	if got, _ := clean("", "  \n\n"); got != "" {
		t.Fatalf("blank text said %q", got)
	}
}

// The cleaner feeds the splitter, as a spoken answer runs
func TestCleanerIntoSplitter(t *testing.T) {
	answer := "**Sure!** Here is the plan.\n\n- Buy milk.\n- Feed the cat, twice.\n\n```\nnot this\n```\nDone."
	var c Cleaner
	s := NewSplitter(SplitOptions{First: 30, Max: 60})
	var got []string
	for _, r := range answer {
		got = append(got, s.Write(c.Write(string(r)))...)
	}
	got = append(got, s.Write(c.Flush())...)
	got = append(got, s.Flush()...)
	want := []string{"Sure! Here is the plan.", "Buy milk. Feed the cat, twice.", "Done."}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// A config that only listens is a transcription model's and never a speech one's, and one that answers in audio
// is not said to transcribe
func TestHearingIsNotSpeaking(t *testing.T) {
	listens := map[string]string{"model_type": "whisper", "architectures": "WhisperForConditionalGeneration"}
	if _, speaks := Detect(listens); speaks || !Hears(listens) || Metadata(listens)[KeyHears] == "" || FamilyOf(Metadata(listens)) != "" {
		t.Fatalf("a listener's metadata %v", Metadata(listens))
	}
	speaks := map[string]string{"model_type": "example_tts", "num_audio_codebook": "8"}
	if Hears(speaks) || Metadata(speaks)[KeyHears] != "" || FamilyOf(Metadata(speaks)) == "" {
		t.Fatalf("a speaker's metadata %v", Metadata(speaks))
	}
	if codec := map[string]string{"model_type": "whisper_tokenizer", "sample_rate": "16000"}; Hears(codec) || Metadata(codec) != nil {
		t.Fatalf("a codec's metadata %v", Metadata(codec))
	}
}

// What a repository's listing files as transcribing is a transcription model, a speech model filed so is both, a
// part is neither, and a rebuild from the files alone keeps what the listing said
func TestFiledHearing(t *testing.T) {
	speaks, hears := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION
	language := &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}
	filed := AsHearing(language)
	if filed.GetKind() != hears || len(filed.GetKinds()) != 0 || language.GetKind() != v1.ModelKind_MODEL_KIND_LANGUAGE || !slices.Equal(Kinds(filed), []v1.ModelKind{hears}) {
		t.Fatalf("filed %v from %v", filed, language)
	}
	if both := AsHearing(&v1.Descriptor{Kind: speaks}); both.GetKind() != speaks || !slices.Equal(Kinds(both), []v1.ModelKind{speaks, hears}) || AsHearing(both) != both {
		t.Fatalf("a speech model filed as transcribing: %v", both)
	}
	if part := (&v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_COMPONENT}); AsHearing(part) != part {
		t.Fatal("a component was made a transcription model")
	}
	if kept := Kept(&v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}, filed); kept.GetKind() != hears {
		t.Fatalf("rebuilt %v", kept)
	}
	// A speech checkpoint its repository made of weights that transcribe by their own config goes on transcribing
	if made := AsFiled(&v1.Descriptor{Kind: hears, Metadata: map[string]string{KeyHears: "true"}}); !slices.Equal(Kinds(made), []v1.ModelKind{speaks, hears}) {
		t.Fatalf("filed as speech: %v", made)
	}
	// A part of a checkpoint is a component alone
	if part := AsPart(AsHearing(&v1.Descriptor{Kind: speaks}), "default"); !slices.Equal(Kinds(part), []v1.ModelKind{v1.ModelKind_MODEL_KIND_COMPONENT}) {
		t.Fatalf("part %v", part)
	}
}
