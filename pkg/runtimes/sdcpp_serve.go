package runtimes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/triage"
)

const sdcppCapabilitiesPath = "/sdcpp/v1/capabilities"

// The settings of a generation a diffusion server lists its default for, by the server's own names.
var generationDefaults = []string{"width", "height", "batch_count", "video_frames", "fps"}

func (SDCpp) Metrics() *v1.MetricNames { return &v1.MetricNames{HealthPath: SDCpp{}.Health().Path} }

// One generation at a time, which sd-server runs to the end before the next
func (SDCpp) Capacity(map[string]string) uint32 { return 1 }

// No context, text in and generated images or video out, offload when parts stream from host memory
func (SDCpp) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	inv, err := baseInventory(in, params)
	if err != nil {
		return nil, err
	}
	inv.Modalities = append([]string{"text"}, in.Descriptor.GetGenerates()...)
	if params["offload"] == "on" && inv.ThroughputClass == ThroughputDevice {
		inv.ThroughputClass = ThroughputOffload
	}
	return inv, nil
}

// ProbeCapabilities reads /capabilities from a running stable-diffusion.cpp server and stores
// its modes, supported inputs, and defaults directly onto inv.Media.
func (SDCpp) ProbeCapabilities(ctx context.Context, endpoint string, inv *v1.RuntimeInventory) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(endpoint, "/")+sdcppCapabilitiesPath, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("capabilities answered %d", resp.StatusCode)
	}
	media, err := ParseDiffusionCapabilities(raw)
	if err != nil {
		return err
	}
	if inv != nil {
		inv.Media = media
	}
	return nil
}

// ParseDiffusionCapabilities parses stable-diffusion.cpp's /capabilities JSON into MediaCapabilities.
func ParseDiffusionCapabilities(raw []byte) (*v1.MediaCapabilities, error) {
	var caps struct {
		SupportedModes []string                  `json:"supported_modes"`
		FeaturesByMode map[string]map[string]any `json:"features_by_mode"`
		DefaultsByMode map[string]map[string]any `json:"defaults_by_mode"`
	}
	if err := json.Unmarshal(raw, &caps); err != nil {
		return nil, fmt.Errorf("capabilities: %w", err)
	}
	if len(caps.SupportedModes) == 0 {
		return nil, fmt.Errorf("capabilities list no generation mode")
	}
	byMode := map[string]*v1.MediaModeCapabilities{}
	ensure := func(mode string) *v1.MediaModeCapabilities {
		mc, ok := byMode[mode]
		if !ok {
			mc = &v1.MediaModeCapabilities{}
			byMode[mode] = mc
		}
		return mc
	}
	for mode, listed := range caps.DefaultsByMode {
		set := map[string]int32{}
		for _, name := range generationDefaults {
			if n, ok := listed[name].(float64); ok && n >= 1 {
				set[name] = int32(n)
			}
		}
		if sampling, ok := listed["sample_params"].(map[string]any); ok {
			if n, ok := sampling["sample_steps"].(float64); ok && n >= 1 {
				set["sample_steps"] = int32(n)
			}
		}
		if len(set) > 0 {
			ensure(mode).Defaults = set
		}
	}
	for mode, features := range caps.FeaturesByMode {
		for name, on := range features {
			if on, plain := on.(bool); plain {
				mc := ensure(mode)
				if mc.Inputs == nil {
					mc.Inputs = map[string]bool{}
				}
				mc.Inputs[name] = on
			}
		}
	}
	out := &v1.MediaCapabilities{Modes: caps.SupportedModes}
	if len(byMode) > 0 {
		out.ByMode = byMode
	}
	return out, nil
}

// sd-server announces its address before it listens and exits without a word when the listen fails
var sdListenRe = regexp.MustCompile(`listening on: https?://\S*:(\d+)`)

// The listen announcement in the log of a launch that exited before answering health, the bind having failed
func (SDCpp) PortRule() triage.Rule {
	return triage.Rule{
		ID:      portRuleID,
		Summary: "stable-diffusion.cpp exited right after announcing its port, which another process holds",
		Hint:    "reserve another port and launch again",
		Match: func(line string) (map[string]string, bool) {
			if m := sdListenRe.FindStringSubmatch(line); m != nil {
				return map[string]string{"port": m[1]}, true
			}
			return nil, false
		},
	}
}
