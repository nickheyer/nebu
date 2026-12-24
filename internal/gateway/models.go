package gateway

import (
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/pkg/bodyparse"
	"github.com/lotekrelay/nebu/pkg/chattemplate"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// Answers liveness with the count of ready routes
func (g *Gateway) healthz(w http.ResponseWriter, _ *http.Request) {
	ready := 0
	for _, rt := range g.pools.Routes() {
		if rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_READY {
			ready++
		}
	}
	chat.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "models": ready})
}

// The pool a route's rules resolved to first, false when it resolved to none the store holds
func (g *Gateway) routePool(rt *v1.Route) (datalayer.Pool, bool) {
	for _, id := range rt.GetStatus().GetPoolIds() {
		if p, ok := g.store.Pool(datalayer.PoolID(id)); ok {
			return p, true
		}
	}
	return datalayer.Pool{}, false
}

// The generation modes for an endpoint or its route's persisted inventory (for imported/forwarded/adopted routes).
func (g *Gateway) routeModes(rt *v1.Route, instance string) []string {
	if instance != "" {
		if modes := g.instances.Modes(instance); len(modes) > 0 {
			return modes
		}
	}
	return runtimes.MediaModesOf(rt.GetStatus().GetInventory())
}

// The supported inputs for a media mode from the local instance or the route's persisted inventory.
func (g *Gateway) routeInputs(rt *v1.Route, instance, mode string) map[string]bool {
	if instance != "" {
		if takes := g.instances.Inputs(instance, mode); takes != nil {
			return takes
		}
	}
	return runtimes.MediaInputsOf(rt.GetStatus().GetInventory(), mode)
}

// The default numeric settings for a media mode from the local instance or the route's persisted inventory.
func (g *Gateway) routeMediaDefaults(rt *v1.Route, instance, mode string) map[string]int {
	if instance != "" {
		if defs := g.instances.MediaDefaults(instance, mode); len(defs) > 0 {
			return defs
		}
	}
	return runtimes.MediaDefaultsOf(rt.GetStatus().GetInventory(), mode)
}

// What a route serves, images and video for media pools by their instances' modes or persisted inventory, a pooled output alone for those launches, chat otherwise with the audio endpoints its instances serve
func (g *Gateway) capabilities(rt *v1.Route) []string {
	pool, ok := g.routePool(rt)
	isOpaque := (ok && g.runtimes.API(pool.Runtime) == v1.ApiFlavor_API_FLAVOR_OPAQUE) || rt.GetStatus().GetInventory().GetCustom() != nil
	if isOpaque {
		ci := rt.GetStatus().GetInventory().GetCustom()
		wf := ci.GetWireFlavor()
		if wf == v1.ApiFlavor_API_FLAVOR_UNSPECIFIED || wf == v1.ApiFlavor_API_FLAVOR_OPAQUE {
			out := []string{"custom"}
			if len(ci.GetOperations()) > 0 || ci.GetToolServer() != "" {
				out = append(out, "tools")
			}
			return out
		}
	}
	isMedia := (ok && g.runtimes.API(pool.Runtime) == v1.ApiFlavor_API_FLAVOR_SDCPP) || rt.GetStatus().GetInventory().GetMedia() != nil
	if !isMedia {
		if only := poolingOnly(rt.GetStatus().GetInventory()); only != "" {
			return []string{only}
		}
		audio, chats := g.ownAudio(rt)
		// The gateway transcribes through an audio chat model, so to a client it transcribes
		if chats && !slices.Contains(audio, runtimes.CapabilityTranscription) && slices.Contains(rt.GetStatus().GetInventory().GetModalities(), "audio") {
			audio = append(audio, runtimes.CapabilityTranscription)
			slices.Sort(audio)
		}
		if chats {
			return append([]string{"completion", "tools"}, audio...)
		}
		return audio
	}
	out := []string{}
	addModes := func(modes []string) {
		for _, mode := range modes {
			c := mediaCapability[mode]
			if c != "" && !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	if ok {
		for _, ep := range g.store.Endpoints(pool.ID, nil) {
			addModes(g.routeModes(rt, ep.Labels()[datalayer.LabelInstance]))
		}
	}
	if len(out) == 0 {
		addModes(runtimes.MediaModesOf(rt.GetStatus().GetInventory()))
	}
	slices.Sort(out)
	return out
}

// The capability a generation mode is listed as
var mediaCapability = map[string]string{modeImage: "images", modeVideo: "videos"}

// What a media route's models take to work from beside a prompt, by the capability it is given for: image, video
// and audio, as their runtimes said of themselves. A runtime that said nothing is taken to read a picture for an
// image and all three for a video. Nil for a route that makes no media
func (g *Gateway) references(rt *v1.Route) map[string][]string {
	pool, ok := g.routePool(rt)
	isMedia := (ok && g.runtimes.API(pool.Runtime) == v1.ApiFlavor_API_FLAVOR_SDCPP) || rt.GetStatus().GetInventory().GetMedia() != nil
	if !isMedia {
		return nil
	}
	out := map[string][]string{}
	add := func(instance string) {
		for _, mode := range g.routeModes(rt, instance) {
			c := mediaCapability[mode]
			if c == "" {
				continue
			}
			takes := g.routeInputs(rt, instance, mode)
			kinds := map[string]bool{
				kindImage: takes == nil || takes["init_image"] || takes["ref_images"] || mode == modeVideo && takes["end_image"],
				kindVideo: mode == modeVideo && (takes == nil || takes["ref_videos"]),
				kindAudio: mode == modeVideo && (takes == nil || takes["ref_audios"]),
			}
			if out[c] == nil {
				out[c] = []string{}
			}
			for _, kind := range []string{kindImage, kindVideo, kindAudio} {
				if kinds[kind] && !slices.Contains(out[c], kind) {
					out[c] = append(out[c], kind)
				}
			}
		}
	}
	if ok {
		for _, ep := range g.store.Endpoints(pool.ID, nil) {
			add(ep.Labels()[datalayer.LabelInstance])
		}
	}
	if len(out) == 0 {
		add("")
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// The settings a media request may leave out, by the name a request gives each and the name sd-server lists its
// default under
var mediaSettings = map[string]map[string]string{
	modeImage: {"width": "width", "height": "height", "steps": "sample_steps", "n": "batch_count"},
	modeVideo: {"width": "width", "height": "height", "steps": "sample_steps", "frames": "video_frames", "fps": "fps"},
}

// What a media route's models make of a request that leaves a setting out, by the capability it is given for and the
// name a request gives the setting: size, steps and count for an image, size, steps, frames, frame rate and the
// length those two come to for a video. Each is what the model's server listed of itself, which its launch or its
// model's recipe set, the count and the frame rate falling back on what the gateway itself counts a request with. A
// setting no server listed is left out, as is one the route's instances differ on. Nil for a route that makes no media
func (g *Gateway) mediaDefaults(rt *v1.Route) map[string]map[string]any {
	pool, ok := g.routePool(rt)
	isMedia := (ok && g.runtimes.API(pool.Runtime) == v1.ApiFlavor_API_FLAVOR_SDCPP) || rt.GetStatus().GetInventory().GetMedia() != nil
	if !isMedia {
		return nil
	}
	// A setting instances differ on is held at zero, which no server lists
	found := map[string]map[string]int{}
	add := func(instance string) {
		for _, mode := range g.routeModes(rt, instance) {
			c := mediaCapability[mode]
			if c == "" {
				continue
			}
			listed := map[string]int{}
			maps.Copy(listed, g.routeMediaDefaults(rt, instance, mode))
			switch mode {
			case modeImage:
				if listed["batch_count"] == 0 {
					listed["batch_count"] = sdcppImages
				}
			case modeVideo:
				listed["fps"] = g.frameRateFor(rt, instance)
			}
			if found[c] == nil {
				found[c] = map[string]int{}
			}
			for field, from := range mediaSettings[mode] {
				n, named := listed[from]
				if !named {
					continue
				}
				if was, had := found[c][field]; had && was != n {
					n = 0
				}
				found[c][field] = n
			}
		}
	}
	if ok {
		for _, ep := range g.store.Endpoints(pool.ID, nil) {
			add(ep.Labels()[datalayer.LabelInstance])
		}
	}
	if len(found) == 0 {
		add("")
	}
	if len(found) == 0 {
		return nil
	}
	out := map[string]map[string]any{}
	for c, fields := range found {
		entry := map[string]any{}
		for field, n := range fields {
			if n > 0 {
				entry[field] = n
			}
		}
		if frames, fps := fields["frames"], fields["fps"]; frames > 0 && fps > 0 {
			entry["seconds"] = math.Round(float64(frames)/float64(fps)*100) / 100
		}
		if len(entry) > 0 {
			out[c] = entry
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// The audio paths a route's servers answer and whether they chat: what its instances say, else the pool's own
// modality for a server joined by address.
func (g *Gateway) ownAudio(rt *v1.Route) ([]string, bool) {
	var audio []string
	chats := true
	if pool, ok := g.routePool(rt); ok {
		audio, chats = g.audio(pool)
	}
	if ac := rt.GetStatus().GetInventory().GetAudio(); ac != nil && len(audio) == 0 {
		audio = append(audio, ac.GetCapabilities()...)
		chats = ac.GetChats()
	}
	for modality, capability := range map[string]string{runtimes.ModalitySpeech: runtimes.CapabilitySpeech, runtimes.ModalityTranscription: runtimes.CapabilityTranscription} {
		if slices.Contains(rt.GetStatus().GetInventory().GetModalities(), modality) && !slices.Contains(audio, capability) {
			audio = append(audio, capability)
		}
	}
	slices.Sort(audio)
	return audio, chats
}

func (g *Gateway) audio(pool datalayer.Pool) ([]string, bool) {
	out, chats := []string{}, true
	for _, ep := range g.store.Endpoints(pool.ID, nil) {
		caps, ok := g.instances.Audio(ep.Labels()[datalayer.LabelInstance])
		chats = chats && ok
		for _, c := range caps {
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	slices.Sort(out)
	return out, chats
}

// Reasoning notes: https://openrouter.ai/docs/api/api-reference/models/get-models
func (g *Gateway) reasoning(rt *v1.Route) map[string]any {
	format := func(levels []string, about map[string]string, standard string, toggle bool) map[string]any {
		if len(levels) == 0 && !toggle {
			return nil
		}
		out := map[string]any{}
		if len(levels) > 0 {
			levels = slices.Clone(levels)
			slices.Reverse(levels)
			out["supported_efforts"] = levels
		}
		if toggle {
			out["toggle"] = true
		}
		if standard != "" {
			out["default_effort"] = standard
		}
		if len(about) > 0 {
			out["descriptions"] = about
		}
		return out
	}
	if pool, ok := g.routePool(rt); ok {
		for _, ep := range g.store.Endpoints(pool.ID, nil) {
			levels, about, standard, toggle := g.instances.Efforts(ep.Labels()[datalayer.LabelInstance])
			if len(levels) > 0 || toggle {
				return format(levels, about, standard, toggle)
			}
			if tpl := chattemplate.FromLabels(ep.Labels()); tpl != nil {
				levels, toggle := chattemplate.ReasoningOptions(tpl)
				if len(levels) > 0 || toggle {
					return format(levels, nil, "", toggle)
				}
			}
		}
	}
	if rc := rt.GetStatus().GetInventory().GetReasoning(); rc != nil {
		var levels []string
		if rc.GetReadsEffort() {
			levels = rc.GetEfforts()
		}
		return format(levels, rc.GetEffortDescriptions(), rc.GetDefaultEffort(), rc.GetToggle())
	}
	return nil
}

// What a launch that answers no chat does instead, when it does one thing alone: a pooled output, speech, or the
// writing out of it. Empty for every other launch
func poolingOnly(inv *v1.RuntimeInventory) string {
	if mods := inv.GetModalities(); len(mods) == 1 && (slices.Contains(runtimes.PoolingModalities, mods[0]) || mods[0] == runtimes.ModalitySpeech || mods[0] == runtimes.ModalityTranscription) {
		return mods[0]
	}
	return ""
}

// The base model a route's pool serves, empty when no pool resolved
func (g *Gateway) family(rt *v1.Route) string {
	pool, _ := g.routePool(rt)
	return pool.Model
}

// Context length, quantization, accelerator, modalities and throughput class of the launch serving a route
func inventoryEntry(inv *v1.RuntimeInventory) map[string]any {
	return map[string]any{
		"context_length":   inv.GetContextLength(),
		"quantization":     inv.GetQuantization(),
		"accelerator":      inv.GetAccelerator(),
		"modalities":       append([]string{}, inv.GetModalities()...),
		"throughput_class": inv.GetThroughputClass(),
	}
}

// The model an Ollama show request names under its older name field
func showName(doc bodyparse.Document) string {
	v, ok := doc.Field("name")
	if !ok || len(v) == 0 || v[0] != '"' {
		return ""
	}
	var name string
	if json.Unmarshal(v, &name) != nil {
		return ""
	}
	return name
}

// A route as a model in the client's protocol
func (g *Gateway) modelEntry(api v1.ApiFlavor, rt *v1.Route) map[string]any {
	created, updated := rt.GetMeta().GetCreatedAt().AsTime(), rt.GetMeta().GetUpdatedAt().AsTime()
	inv := rt.GetStatus().GetInventory()
	switch api {
	case v1.ApiFlavor_API_FLAVOR_OLLAMA:
		return map[string]any{
			"name":        rt.GetName(),
			"model":       rt.GetName(),
			"modified_at": updated.UTC().Format(time.RFC3339Nano),
			"size":        0,
			"digest":      "",
			"details":     map[string]any{"family": g.family(rt), "format": "", "parameter_size": "", "quantization_level": inv.GetQuantization()},
			"inventory":   inventoryEntry(inv),
		}
	case v1.ApiFlavor_API_FLAVOR_ANTHROPIC:
		return map[string]any{"id": rt.GetName(), "type": "model", "display_name": rt.GetName(), "created_at": created.UTC().Format(time.RFC3339), "inventory": inventoryEntry(inv)}
	}
	entry := map[string]any{
		"id":           rt.GetName(),
		"object":       "model",
		"created":      created.Unix(),
		"owned_by":     "nebu",
		"ready":        rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_READY,
		"capabilities": g.capabilities(rt),
		"inventory":    inventoryEntry(inv),
	}
	if r := g.reasoning(rt); r != nil {
		entry["reasoning"] = r
	}
	if refs := g.references(rt); refs != nil {
		entry["references"] = refs
	}
	if defaults := g.mediaDefaults(rt); defaults != nil {
		entry["defaults"] = defaults
	}
	return entry
}

// Lists routes as models in the client's protocol, draining ones hidden and the Ollama ps list showing ready ones
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	api := chat.Detect(r)
	var listed []*v1.Route
	data := []map[string]any{}
	for _, rt := range g.pools.Routes() {
		state := rt.GetStatus().GetState()
		if state == v1.RouteState_ROUTE_STATE_DRAINING || r.URL.Path == chat.OllamaPs && state != v1.RouteState_ROUTE_STATE_READY {
			continue
		}
		listed = append(listed, rt)
		data = append(data, g.modelEntry(api, rt))
	}
	switch api {
	case v1.ApiFlavor_API_FLAVOR_OLLAMA:
		chat.WriteJSON(w, http.StatusOK, map[string]any{"models": data})
	case v1.ApiFlavor_API_FLAVOR_ANTHROPIC:
		resp := map[string]any{"data": data, "has_more": false}
		if len(listed) > 0 {
			resp["first_id"], resp["last_id"] = listed[0].GetName(), listed[len(listed)-1].GetName()
		}
		chat.WriteJSON(w, http.StatusOK, resp)
	default:
		chat.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	}
}

// Answers one model in the client's protocol
func (g *Gateway) model(w http.ResponseWriter, r *http.Request) {
	api := chat.Detect(r)
	name, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, modelsPath+"/"))
	rt, ok := g.pools.Route(name)
	if !ok || rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_DRAINING {
		chat.ClientOf(api).Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeModelNotFound, Message: "model " + name + " not found"})
		return
	}
	chat.WriteJSON(w, http.StatusOK, g.modelEntry(api, rt))
}

// Answers Ollama's show request from the route and the pool behind it
func (g *Gateway) show(w http.ResponseWriter, r *http.Request) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OLLAMA)
	body, err := readBody(w, r)
	if err != nil {
		client.Error(w, failureOf(err))
		return
	}
	name := ""
	if doc, err := parseDoc(r.URL.Path, body); err == nil {
		if name, _ = doc.Model(); name == "" {
			name = showName(doc)
		}
	}
	rt, ok := g.pools.Route(name)
	if !ok {
		client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeModelNotFound, Message: "model " + name + " not found"})
		return
	}
	pool, _ := g.routePool(rt)
	inv := rt.GetStatus().GetInventory()
	chat.WriteJSON(w, http.StatusOK, map[string]any{
		"modelfile":    "",
		"parameters":   "",
		"template":     "",
		"details":      map[string]any{"family": pool.Model, "format": "", "parameter_size": "", "quantization_level": inv.GetQuantization()},
		"model_info":   map[string]any{"nebu.pool": string(pool.ID), "nebu.runtime": pool.Runtime, "nebu.owner": rt.GetOwnerKind() + "/" + rt.GetOwnerId(), "nebu.context_length": inv.GetContextLength(), "nebu.accelerator": inv.GetAccelerator(), "nebu.throughput_class": inv.GetThroughputClass(), "nebu.modalities": append([]string{}, inv.GetModalities()...)},
		"capabilities": g.capabilities(rt),
	})
}

// Answers the version the Ollama API reports
func (g *Gateway) version(w http.ResponseWriter, _ *http.Request) {
	chat.WriteJSON(w, http.StatusOK, map[string]any{"version": g.cfg.Version})
}
