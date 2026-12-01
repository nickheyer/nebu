package speech

import (
	"strings"
	"unicode"
)

// The letters and digits of a name, lowercase, so that OmniVoice, omni-voice and omni_voice are one name
func plain(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Named is the family a model's name says it is, for a server whose checkpoint nebu never read: one joined to a pool
// by its address, or run by another member of a mesh. It is the family whose id or type the name holds, the longest
// when it holds several, and empty when it holds none
func Named(model string) string {
	name := plain(model)
	if name == "" {
		return ""
	}
	best, length := "", 0
	for i := range families {
		for _, word := range append([]string{families[i].ID}, families[i].Types...) {
			if w := plain(word); len(w) > length && strings.Contains(name, w) {
				best, length = families[i].ID, len(w)
			}
		}
	}
	return best
}
