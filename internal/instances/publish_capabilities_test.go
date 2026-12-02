package instances

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nickheyer/nebu/internal/instances/fake"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// A capabilities answer gives the modes a server generates in and, by mode, what a request may give its model to work
// from, a server that lists none answering none
func TestReadCapabilities(t *testing.T) {
	modes, inputs, _, err := readCapabilities([]byte(`{"supported_modes":["vid_gen"],"features_by_mode":{"vid_gen":{"init_image":false,"ref_images":true,"ref_videos":true,"model":"x"}}}`))
	if err != nil || len(modes) != 1 || modes[0] != "vid_gen" {
		t.Fatalf("modes %v %v", modes, err)
	}
	if got := inputs["vid_gen"]; len(got) != 3 || got["init_image"] || !got["ref_images"] || !got["ref_videos"] {
		t.Fatalf("inputs %v", inputs)
	}
	if _, inputs, defaults, err := readCapabilities([]byte(`{"supported_modes":["img_gen"]}`)); err != nil || inputs != nil || defaults != nil {
		t.Fatalf("a server listing no features and no defaults: %v %v %v", inputs, defaults, err)
	}
	if _, _, _, err := readCapabilities([]byte(`{"supported_modes":[]}`)); err == nil {
		t.Fatal("a server generating in no mode was taken")
	}
}

// A capabilities answer gives, by mode, what a request that leaves a setting out is made at, a setting the server
// lists no number above zero for left out
func TestReadCapabilityDefaults(t *testing.T) {
	_, _, defaults, err := readCapabilities([]byte(`{"supported_modes":["img_gen","vid_gen"],"defaults_by_mode":{
		"img_gen":{"prompt":"","width":1024,"height":768,"batch_count":2,"seed":42,"strength":0.75,"sample_params":{"scheduler":"discrete","sample_steps":28,"eta":null}},
		"vid_gen":{"width":832,"height":null,"video_frames":33,"fps":16,"sample_params":{"sample_steps":0}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := defaults["img_gen"]; len(got) != 4 || got["width"] != 1024 || got["height"] != 768 || got["batch_count"] != 2 || got["sample_steps"] != 28 {
		t.Fatalf("image defaults %v", got)
	}
	if got := defaults["vid_gen"]; len(got) != 3 || got["width"] != 832 || got["video_frames"] != 33 || got["fps"] != 16 {
		t.Fatalf("video defaults %v", got)
	}
	if _, _, defaults, err := readCapabilities([]byte(`{"supported_modes":["img_gen"],"defaults_by_mode":{"img_gen":{"width":null,"sample_params":"none"}}}`)); err != nil || defaults != nil {
		t.Fatalf("a server listing no number: %v %v", defaults, err)
	}
}

// What a diffusion server lists of itself at ready is kept with its instance, and is what the gateway is told the
// instance makes of a request that leaves a setting out
func TestReadModesKeepsDefaults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sdcppCapabilities {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"supported_modes":["img_gen","vid_gen"],
			"features_by_mode":{"img_gen":{"init_image":true},"vid_gen":{"init_image":true,"ref_videos":false}},
			"defaults_by_mode":{"img_gen":{"width":1024,"height":1024,"batch_count":null,"sample_params":{"sample_steps":8}},
				"vid_gen":{"width":832,"height":480,"video_frames":81,"fps":16,"sample_params":{"sample_steps":20}}}}`)
	}))
	defer srv.Close()
	m := plannedManager(t, ctx)
	in := m.newInstance(&v1.Instance{Id: "i1", Name: "draw", RuntimeId: fake.RuntimeID, Endpoint: srv.URL, State: v1.InstanceState_INSTANCE_STATE_READY}, plannedRuntime{})
	m.mu.Lock()
	m.list = append(m.list, in)
	m.mu.Unlock()
	if err := m.readModes(ctx, func(string, ...any) {}, in); err != nil {
		t.Fatal(err)
	}
	if got := m.MediaDefaults("i1", "img_gen"); len(got) != 3 || got["width"] != 1024 || got["height"] != 1024 || got["sample_steps"] != 8 {
		t.Fatalf("image defaults %v", got)
	}
	if got := m.MediaDefaults("i1", "vid_gen"); len(got) != 5 || got["width"] != 832 || got["height"] != 480 || got["video_frames"] != 81 || got["fps"] != 16 || got["sample_steps"] != 20 {
		t.Fatalf("video defaults %v", got)
	}
	if got := m.Inputs("i1", "vid_gen"); !got["init_image"] || got["ref_videos"] {
		t.Fatalf("inputs %v", got)
	}
	if got := m.MediaDefaults("i2", "img_gen"); got != nil {
		t.Fatalf("an instance this node does not run lists %v", got)
	}
}
