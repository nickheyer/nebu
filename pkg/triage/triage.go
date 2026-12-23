// Package triage matches runtime failures and explains them, warning and nothing more.
package triage

import (
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Runtime failure pattern and explanations
type Rule struct {
	ID       string
	Summary  string
	Hint     string
	Match    func(line string) (map[string]string, bool)
	Over     []string
	Fallback bool
}

// Failure rules for one runtime.
type Set interface {
	ID() string
	Description() string
	Rules() []Rule
}

// Reports the first matching log line for each rule
func Scan(sets []Set, lines []string) []*v1.TriageHit {
	var hits []*v1.TriageHit
	for _, set := range sets {
		var found []*v1.TriageHit
		over := map[string]bool{}
		fallback := map[string]bool{}
		reasons := 0
		for _, r := range set.Rules() {
			for _, line := range lines {
				names, ok := r.Match(line)
				if !ok {
					continue
				}
				found = append(found, &v1.TriageHit{
					Id:      r.ID,
					Summary: fill(r.Summary, names),
					Hint:    fill(r.Hint, names),
					Line:    line,
				})
				for _, id := range r.Over {
					over[id] = true
				}
				if r.Fallback {
					fallback[r.ID] = true
				} else {
					reasons++
				}
				break
			}
		}
		for _, h := range found {
			if !over[h.GetId()] && !(fallback[h.GetId()] && reasons > 0) {
				hits = append(hits, h)
			}
		}
	}
	return hits
}

func Lead(hits []*v1.TriageHit) string {
	if len(hits) == 0 {
		return ""
	}
	summary, hint := hits[0].GetSummary(), hits[0].GetHint()
	if hint == "" {
		return summary
	}
	return summary + ": " + hint
}

// Replaces every ${name} with what the match found
func fill(s string, names map[string]string) string {
	for k, v := range names {
		s = strings.ReplaceAll(s, "${"+k+"}", v)
	}
	return s
}

// A rule that matches when a line holds any of the phrases, case insensitively
func anyOf(phrases ...string) func(string) (map[string]string, bool) {
	return func(line string) (map[string]string, bool) {
		lower := strings.ToLower(line)
		for _, p := range phrases {
			if strings.Contains(lower, strings.ToLower(p)) {
				return nil, true
			}
		}
		return nil, false
	}
}

// A rule that matches when a line holds every phrase, case insensitively
func allOf(phrases ...string) func(string) (map[string]string, bool) {
	return func(line string) (map[string]string, bool) {
		lower := strings.ToLower(line)
		for _, p := range phrases {
			if !strings.Contains(lower, strings.ToLower(p)) {
				return nil, false
			}
		}
		return nil, true
	}
}

// A rule that matches when any of the given matchers matches
func anyMatcher(matchers ...func(string) (map[string]string, bool)) func(string) (map[string]string, bool) {
	return func(line string) (map[string]string, bool) {
		for _, m := range matchers {
			if vars, ok := m(line); ok {
				return vars, true
			}
		}
		return nil, false
	}
}

// Whether a line holds a phrase exactly as written
func contains(line, phrase string) bool { return strings.Contains(line, phrase) }

// Returns trimmed text after the last occurrence of a phrase.
func tailAfter(line, phrase string) (string, bool) {
	i := strings.LastIndex(line, phrase)
	if i < 0 {
		return "", false
	}
	return strings.TrimSpace(line[i+len(phrase):]), true
}

// Returns text between a phrase and the next closing quote.
func quotedAfter(line, phrase, quote string) (string, bool) {
	i := strings.Index(line, phrase)
	if i < 0 {
		return "", false
	}
	rest := line[i+len(phrase):]
	end := strings.Index(rest, quote)
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}
