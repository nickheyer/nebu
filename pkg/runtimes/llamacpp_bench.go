package runtimes

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	// FactBenchCaps is the install fact holding JSON-encoded [BenchCapabilities] for llama-bench.
	FactBenchCaps = "bench_capabilities"
	// FactBenchLoadMode is the install fact summarizing weight loading flags supported by llama-bench.
	FactBenchLoadMode = "bench_load_mode"
)

// BenchFlag describes one command-line option accepted by an installed llama-bench binary.
type BenchFlag struct {
	Canonical   string   `json:"canonical"`
	Aliases     []string `json:"aliases,omitempty"`
	ValueSpec   string   `json:"value_spec,omitempty"`
	Choices     []string `json:"choices,omitempty"`
	Default     string   `json:"default,omitempty"`
	TakesValue  bool     `json:"takes_value,omitempty"`
	Description string   `json:"description,omitempty"`
}

// BenchCapabilities stores the CLI flags, choices, defaults, and feature flags parsed from llama-bench --help.
type BenchCapabilities struct {
	Flags          []BenchFlag `json:"flags,omitempty"`
	LoadModeFlag   string      `json:"load_mode_flag,omitempty"`
	LoadModes      []string    `json:"load_modes,omitempty"`
	SupportsJSONL  bool        `json:"supports_jsonl,omitempty"`
	SupportsWarmup bool        `json:"supports_warmup,omitempty"`
	WarmupFlag     string      `json:"warmup_flag,omitempty"`
}

// ParseBenchHelp parses llama-bench --help output into a [BenchCapabilities] descriptor.
func ParseBenchHelp(help string) *BenchCapabilities {
	caps := &BenchCapabilities{}
	lines := strings.Split(strings.ReplaceAll(help, "\r\n", "\n"), "\n")

	byCanonical := map[string]int{}
	current := -1
	var descLines []string

	flush := func() {
		if current < 0 {
			return
		}
		f := &caps.Flags[current]
		fullDesc := strings.TrimSpace(strings.Join(descLines, " "))
		if fullDesc != "" {
			if f.Description == "" {
				f.Description = fullDesc
			} else if !strings.Contains(f.Description, fullDesc) {
				f.Description = strings.TrimSpace(f.Description + " " + fullDesc)
			}
			if f.Default == "" {
				f.Default = parseBenchDefault(fullDesc)
			}
			if len(f.Choices) == 0 && f.TakesValue {
				f.Choices = parseBenchDescChoices(descLines)
			}
		}
		current = -1
		descLines = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "---") || strings.HasPrefix(trimmed, "===") {
			flush()
			continue
		}
		if flag, ok := parseBenchFlagLine(line); ok {
			flush()
			if idx, dup := byCanonical[flag.Canonical]; dup {
				mergeBenchFlag(&caps.Flags[idx], flag)
				current = idx
			} else {
				byCanonical[flag.Canonical] = len(caps.Flags)
				caps.Flags = append(caps.Flags, flag)
				current = len(caps.Flags) - 1
			}
			continue
		}
		if current >= 0 {
			descLines = append(descLines, trimmed)
		}
	}
	flush()

	caps.derive()
	return caps
}

// DecodeBenchCapabilities decodes a JSON string created by [EncodeBenchCapabilities].
// An empty input returns nil without an error.
func DecodeBenchCapabilities(raw string) (*BenchCapabilities, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var caps BenchCapabilities
	if err := json.Unmarshal([]byte(raw), &caps); err != nil {
		return nil, fmt.Errorf("decode bench capabilities: %w", err)
	}
	return &caps, nil
}

// EncodeBenchCapabilities encodes c as compact JSON for persistence in install facts.
// It returns an empty string when c is nil or has no flags.
func EncodeBenchCapabilities(c *BenchCapabilities) string {
	if c == nil || len(c.Flags) == 0 {
		return ""
	}
	data, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return string(data)
}

// Lookup returns the flag definition matching flag (canonical name or alias).
// Any trailing "=value" suffix on flag is ignored.
func (c *BenchCapabilities) Lookup(flag string) (*BenchFlag, bool) {
	if c == nil {
		return nil, false
	}
	name, _, _ := strings.Cut(strings.TrimSpace(flag), "=")
	if name == "" {
		return nil, false
	}
	for i := range c.Flags {
		f := &c.Flags[i]
		if f.Canonical == name || slices.Contains(f.Aliases, name) {
			return f, true
		}
	}
	return nil, false
}

// Has reports whether c supports any of the given flags.
func (c *BenchCapabilities) Has(flags ...string) bool {
	for _, f := range flags {
		if _, ok := c.Lookup(f); ok {
			return true
		}
	}
	return false
}

// FlagFor returns the first candidate flag supported by c, or empty when none match.
func (c *BenchCapabilities) FlagFor(candidates ...string) string {
	for _, cand := range candidates {
		if _, ok := c.Lookup(cand); ok {
			return cand
		}
	}
	return ""
}

// SupportsLoadMode reports whether c supports the named weight loading mode.
func (c *BenchCapabilities) SupportsLoadMode(mode string) bool {
	if c == nil {
		return false
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" || mode == "auto" {
		return true
	}
	if len(c.LoadModes) > 0 {
		return slices.Contains(c.LoadModes, mode)
	}
	if c.LoadModeFlag == "--load-mode" || c.LoadModeFlag == "-lm" {
		return slices.Contains(defaultBenchLoadModes, mode)
	}
	return false
}

// LoadModeSummary returns a compact description of weight loading support suitable for install facts.
func (c *BenchCapabilities) LoadModeSummary() string {
	if c == nil || c.LoadModeFlag == "" {
		return ""
	}
	if len(c.LoadModes) == 0 {
		return c.LoadModeFlag
	}
	return c.LoadModeFlag + ":" + strings.Join(c.LoadModes, ",")
}

// ValidateArgs checks a llama-bench argument vector against the flags, value requirements,
// and enum choices in c. When c is nil or contains no parsed flags, ValidateArgs returns nil.
func (c *BenchCapabilities) ValidateArgs(args []string) error {
	if c == nil || len(c.Flags) == 0 {
		return nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		flag, val, hasEq := strings.Cut(arg, "=")
		spec, ok := c.Lookup(flag)
		if !ok {
			if hint := c.replacementHint(flag); hint != "" {
				return fmt.Errorf("unsupported llama-bench flag %q; %s", flag, hint)
			}
			return fmt.Errorf("unsupported llama-bench flag %q", flag)
		}
		if !spec.TakesValue {
			if hasEq {
				return fmt.Errorf("llama-bench flag %q does not take a value", flag)
			}
			continue
		}
		if !hasEq {
			if i+1 >= len(args) {
				return fmt.Errorf("llama-bench flag %q requires a value", flag)
			}
			next := args[i+1]
			if strings.HasPrefix(next, "-") && !looksLikeNumber(next) && c.Has(next) {
				return fmt.Errorf("llama-bench flag %q requires a value (got flag %q)", flag, next)
			}
			val = next
			i++
		}
		if len(spec.Choices) > 0 {
			if err := validateBenchChoice(flag, spec, val); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *BenchCapabilities) derive() {
	if f, ok := c.Lookup("--load-mode"); ok {
		c.LoadModeFlag = f.Canonical
		if len(f.Choices) > 0 {
			c.LoadModes = slices.Clone(f.Choices)
		}
	} else if f, ok := c.Lookup("-lm"); ok {
		c.LoadModeFlag = f.Canonical
		if len(f.Choices) > 0 {
			c.LoadModes = slices.Clone(f.Choices)
		}
	} else {
		var modes []string
		if f, ok := c.Lookup("--mmap"); ok {
			c.LoadModeFlag = f.Canonical
			modes = append(modes, "auto", "none", "mmap")
		} else if f, ok := c.Lookup("-mmp"); ok {
			c.LoadModeFlag = f.Canonical
			modes = append(modes, "auto", "none", "mmap")
		}
		if c.Has("--mlock", "-ml") {
			if c.LoadModeFlag == "" {
				c.LoadModeFlag = c.FlagFor("--mlock", "-ml")
				modes = append(modes, "auto")
			}
			modes = append(modes, "mlock")
			if c.Has("--mmap", "-mmp") {
				modes = append(modes, "mmap+mlock")
			}
		}
		if c.Has("--direct-io", "-dio") {
			if c.LoadModeFlag == "" {
				c.LoadModeFlag = c.FlagFor("--direct-io", "-dio")
				modes = append(modes, "auto")
			}
			modes = append(modes, "dio")
		}
		c.LoadModes = modes
	}

	if f, ok := c.Lookup("--output"); ok && slices.Contains(f.Choices, "jsonl") {
		c.SupportsJSONL = true
	} else if f, ok := c.Lookup("-o"); ok && slices.Contains(f.Choices, "jsonl") {
		c.SupportsJSONL = true
	}

	if f, ok := c.Lookup("--warmup"); ok {
		c.SupportsWarmup = true
		c.WarmupFlag = f.Canonical
	} else if f, ok := c.Lookup("--no-warmup"); ok {
		c.SupportsWarmup = true
		c.WarmupFlag = f.Canonical
	}
}

func (c *BenchCapabilities) replacementHint(flag string) string {
	switch flag {
	case "--mmap", "-mmp":
		if lm := c.FlagFor("--load-mode", "-lm"); lm != "" {
			if len(c.LoadModes) > 0 {
				return fmt.Sprintf("this binary uses %s (%s)", lm, strings.Join(c.LoadModes, "|"))
			}
			return fmt.Sprintf("this binary uses %s", lm)
		}
	case "--no-mmap":
		if lm := c.FlagFor("--load-mode", "-lm"); lm != "" {
			return fmt.Sprintf("this binary uses %s none", lm)
		}
		if mmp := c.FlagFor("--mmap", "-mmp"); mmp != "" {
			return fmt.Sprintf("this binary uses %s 0", mmp)
		}
	case "--load-mode", "-lm":
		var alt []string
		if mmp := c.FlagFor("--mmap", "-mmp"); mmp != "" {
			alt = append(alt, mmp+" 0|1")
		}
		if ml := c.FlagFor("--mlock", "-ml"); ml != "" {
			alt = append(alt, ml+" 0|1")
		}
		if dio := c.FlagFor("--direct-io", "-dio"); dio != "" {
			alt = append(alt, dio+" 0|1")
		}
		if len(alt) > 0 {
			return fmt.Sprintf("this binary uses %s", strings.Join(alt, ", "))
		}
	case "--direct-io", "-dio":
		if lm := c.FlagFor("--load-mode", "-lm"); lm != "" {
			return fmt.Sprintf("this binary uses %s dio", lm)
		}
	case "--mlock", "-ml":
		if lm := c.FlagFor("--load-mode", "-lm"); lm != "" {
			return fmt.Sprintf("this binary uses %s mlock", lm)
		}
	case "--no-op-offload", "-nopo":
		if opo := c.FlagFor("--op-offload", "-opo"); opo != "" {
			return fmt.Sprintf("this binary uses %s", opo)
		}
	case "--op-offload", "-opo":
		if nopo := c.FlagFor("--no-op-offload", "-nopo"); nopo != "" {
			return fmt.Sprintf("this binary uses %s", nopo)
		}
	case "--repack":
		if alt := c.FlagFor("-rtr", "--no-repack"); alt != "" {
			return fmt.Sprintf("this binary uses %s", alt)
		}
	case "-rtr":
		if alt := c.FlagFor("--repack", "--no-repack"); alt != "" {
			return fmt.Sprintf("this binary uses %s", alt)
		}
	case "--no-repack":
		if alt := c.FlagFor("--repack", "-rtr"); alt != "" {
			return fmt.Sprintf("this binary uses %s 0", alt)
		}
	case "--warmup":
		if nw := c.FlagFor("--no-warmup"); nw != "" {
			return fmt.Sprintf("this binary uses %s", nw)
		}
	case "--no-warmup":
		if w := c.FlagFor("--warmup"); w != "" {
			return fmt.Sprintf("this binary uses %s 0", w)
		}
	}
	return ""
}

var defaultBenchLoadModes = []string{"auto", "none", "mmap", "mlock", "mmap+mlock", "dio"}

// Single-value flags in llama-bench that do not accept comma-separated sweep lists.
var nonSweepBenchFlags = map[string]bool{
	"--output":     true,
	"-o":           true,
	"--output-err": true,
	"-oe":          true,
}

func validateBenchChoice(flag string, spec *BenchFlag, val string) error {
	if slices.Contains(spec.Choices, val) {
		return nil
	}
	if !nonSweepBenchFlags[spec.Canonical] && !nonSweepBenchFlags[flag] && strings.Contains(val, ",") {
		parts := strings.Split(val, ",")
		allValid := len(parts) > 0
		for _, part := range parts {
			if part == "" || !slices.Contains(spec.Choices, part) {
				allValid = false
				break
			}
		}
		if allValid {
			return nil
		}
	}
	return fmt.Errorf("invalid value %q for llama-bench flag %q (supported: %s)", val, flag, strings.Join(spec.Choices, ", "))
}

func parseBenchFlagLine(line string) (BenchFlag, bool) {
	trimmed := strings.TrimSpace(line)
	if !startsNewOption(trimmed) {
		return BenchFlag{}, false
	}

	rest := trimmed
	var names []string
	var inlineSpec string

	for {
		tok, after := nextNonSpaceToken(rest)
		if tok == "" {
			break
		}
		hasComma := strings.HasSuffix(tok, ",")
		cleanTok := strings.TrimSuffix(tok, ",")
		if left, right, hasEq := strings.Cut(cleanTok, "="); hasEq && isBenchFlagToken(left) {
			names = append(names, left)
			inlineSpec = right
			rest = after
			break
		}
		if !isBenchFlagToken(cleanTok) {
			break
		}
		names = append(names, cleanTok)
		rest = after
		if !hasComma {
			break
		}
		rest = strings.TrimLeft(rest, " \t")
	}
	if len(names) == 0 {
		return BenchFlag{}, false
	}

	canonical := names[0]
	for _, n := range names {
		if strings.HasPrefix(n, "--") {
			canonical = n
			break
		}
	}
	var aliases []string
	for _, n := range names {
		if n != canonical && !slices.Contains(aliases, n) {
			aliases = append(aliases, n)
		}
	}

	valueSpec := inlineSpec
	takesValue := inlineSpec != ""
	if !takesValue {
		spec, afterSpec, ok := consumeBenchValueSpec(rest)
		if ok {
			valueSpec = spec
			takesValue = true
			rest = afterSpec
		}
	}

	desc := strings.TrimSpace(rest)
	var choices []string
	if takesValue {
		choices = parseBenchValueChoices(valueSpec)
		if len(choices) == 0 && desc != "" {
			choices = parseBenchDescChoices([]string{desc})
		}
	}
	def := parseBenchDefault(desc)

	return BenchFlag{
		Canonical:   canonical,
		Aliases:     aliases,
		ValueSpec:   valueSpec,
		Choices:     choices,
		Default:     def,
		TakesValue:  takesValue,
		Description: desc,
	}, true
}

func isBenchFlagToken(tok string) bool {
	if len(tok) < 2 || tok[0] != '-' {
		return false
	}
	start := 1
	if tok[1] == '-' {
		if len(tok) < 3 {
			return false
		}
		start = 2
	}
	if !isASCIIAlpha(tok[start]) {
		return false
	}
	for i := start + 1; i < len(tok); i++ {
		if !isFlagWordChar(tok[i]) {
			return false
		}
	}
	return true
}

func nextNonSpaceToken(s string) (tok, rest string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], s[i:]
}

func consumeBenchValueSpec(rest string) (spec, after string, ok bool) {
	spaces := len(rest) - len(strings.TrimLeft(rest, " \t"))
	s := rest[spaces:]
	if s == "" || s[0] == '(' {
		return "", rest, false
	}
	if s[0] == '<' || s[0] == '[' || s[0] == '{' {
		end := scanBracketedValueSpec(s)
		if end > 0 {
			return s[:end], s[end:], true
		}
	}
	if spaces == 1 {
		tok, tail := nextNonSpaceToken(s)
		if isPlaceholderToken(tok) {
			return tok, tail, true
		}
	}
	return "", rest, false
}

// scanBracketedValueSpec returns the end index of a bracketed spec such as "<0|1>" or "<pattern>=<type>;...".
func scanBracketedValueSpec(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<', '[', '{':
			depth++
		case '>', ']', '}':
			if depth > 0 {
				depth--
			}
		case ' ', '\t':
			if depth == 0 {
				return i
			}
		}
	}
	if depth == 0 {
		return len(s)
	}
	return 0
}

func isPlaceholderToken(tok string) bool {
	if tok == "" || tok[0] < 'A' || tok[0] > 'Z' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '/' || c == ',') {
			return false
		}
	}
	return true
}

// parseBenchValueChoices extracts pipe-separated enum choices from "<a|b|c>", "[a|b|c]", or "{a|b|c}".
func parseBenchValueChoices(spec string) []string {
	spec = strings.TrimSpace(spec)
	if len(spec) < 3 {
		return nil
	}
	open, closeCh := spec[0], spec[len(spec)-1]
	if !((open == '<' && closeCh == '>') || (open == '[' && closeCh == ']') || (open == '{' && closeCh == '}')) {
		return nil
	}
	inner := spec[1 : len(spec)-1]
	if !strings.Contains(inner, "|") {
		return nil
	}
	parts := strings.Split(inner, "|")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || strings.Contains(part, "...") || strings.ContainsAny(part, " \t<>[]{}") {
			return nil
		}
		if !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

func parseBenchDescChoices(lines []string) []string {
	if got := parseBenchLabelledChoices(lines); len(got) > 0 {
		return got
	}
	return parseBenchBulletChoices(lines)
}

func isBenchChoiceToken(s string) bool {
	if s == "" || strings.Contains(s, "...") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '+') {
			return false
		}
	}
	return true
}

func parseBenchLabelledChoices(lines []string) []string {
	labels := []string{"choices:", "values:", "available:", "one of:"}
	joined := strings.Join(lines, " ")
	lower := strings.ToLower(joined)
	for _, label := range labels {
		i := strings.Index(lower, label)
		if i < 0 {
			continue
		}
		rest := joined[i+len(label):]
		if cut := strings.IndexAny(rest, ".)"); cut >= 0 {
			rest = rest[:cut]
		}
		var out []string
		for _, part := range strings.Split(rest, ",") {
			part = strings.TrimSpace(part)
			part = strings.TrimPrefix(part, "or ")
			part = trimQuotes(part)
			if !isBenchChoiceToken(part) {
				continue
			}
			if !slices.Contains(out, part) {
				out = append(out, part)
			}
		}
		if len(out) >= 2 {
			return out
		}
	}
	return nil
}

func parseBenchBulletChoices(lines []string) []string {
	var out []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		var rest string
		switch {
		case strings.HasPrefix(t, "- "):
			rest = strings.TrimSpace(t[2:])
		case strings.HasPrefix(t, "* "):
			rest = strings.TrimSpace(t[2:])
		default:
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 || (len(fields) > 1 && !strings.Contains(rest, ":") && !strings.Contains(rest, " - ")) {
			continue
		}
		tok := fields[0]
		if before, _, ok := strings.Cut(tok, ":"); ok {
			tok = before
		}
		tok = trimQuotes(strings.TrimRight(tok, ",;"))
		if specBulletIgnore[strings.ToLower(tok)] || !isBenchChoiceToken(tok) {
			continue
		}
		if !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	if len(out) >= 2 {
		return out
	}
	return nil
}

func parseBenchDefault(desc string) string {
	i := strings.Index(strings.ToLower(desc), "(default:")
	if i < 0 {
		return ""
	}
	after := desc[i+len("(default:"):]
	end := strings.IndexByte(after, ')')
	if end < 0 {
		return ""
	}
	val := strings.TrimSpace(after[:end])
	if cut, _, ok := strings.Cut(val, ","); ok && strings.Contains(strings.ToLower(val), "values:") {
		val = strings.TrimSpace(cut)
	}
	return trimQuotes(val)
}

func mergeBenchFlag(dst *BenchFlag, src BenchFlag) {
	for _, a := range src.Aliases {
		if a != dst.Canonical && !slices.Contains(dst.Aliases, a) {
			dst.Aliases = append(dst.Aliases, a)
		}
	}
	if dst.ValueSpec == "" && src.ValueSpec != "" {
		dst.ValueSpec = src.ValueSpec
	}
	if !dst.TakesValue && src.TakesValue {
		dst.TakesValue = true
	}
	if len(dst.Choices) == 0 && len(src.Choices) > 0 {
		dst.Choices = src.Choices
	}
	if dst.Default == "" && src.Default != "" {
		dst.Default = src.Default
	}
	if dst.Description == "" && src.Description != "" {
		dst.Description = src.Description
	}
}

func looksLikeNumber(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	hasDigit := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
			continue
		}
		if c == '.' {
			continue
		}
		return false
	}
	return hasDigit
}
