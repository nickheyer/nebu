package archs

import (
	"github.com/lotekrelay/nebu/pkg/formats"
)

// The cache a header describes by itself: full on each attention layer, a sliding window on the layers it marks
type Default struct{}

func (Default) ID() string { return "default" }
func (Default) Description() string {
	return "The cache the header describes: a full key and value cache per layer, on one layer in attn_interval for a hybrid model or on the layers a per layer KV head count gives heads, a sliding window on the layers the header marks as windows, and one cache per pass on layers a loop runs again"
}
func (Default) Priority() int       { return 0 }
func (Default) Matches(string) bool { return true }

// Full cache per layer, sized by each layer's KV heads when listed, else one layer per attention
// interval, the layers a header marks as windows (or repeats by a pattern) keeping the window instead
func (Default) CacheLayers(p formats.Params, run Run) ([]float64, error) {
	window := p.SlidingWindow
	if p.NoSliding {
		window = 0
	}
	return layout(p, run, window, func(il int) bool {
		if len(p.SlidingLayers) > 0 {
			return il < len(p.SlidingLayers) && p.SlidingLayers[il]
		}
		if p.SlidingPattern > 0 {
			period := int(p.SlidingPattern)
			return il%period < period-1
		}
		return false
	})
}
