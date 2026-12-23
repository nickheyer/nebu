package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/requestcontrol"
)

// A stable-diffusion.cpp server finishing every image and video job at once
func sdcppServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sdcppImageJob:
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"img1","status":"queued"}`)
		case r.Method == http.MethodPost && r.URL.Path == sdcppVideoJob:
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"vid1","status":"queued"}`)
		case r.URL.Path == sdcppJobs+"img1":
			io.WriteString(w, `{"id":"img1","status":"completed","result":{"output_format":"png","images":[{"index":0,"b64_json":"aW1n"}]}}`)
		case r.URL.Path == sdcppJobs+"vid1":
			io.WriteString(w, `{"id":"vid1","status":"completed","result":{"output_format":"webm","mime_type":"video/webm","fps":16,"frame_count":17,"b64_json":"dmlkZW8="}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Images and videos run on media pools through the media configuration, one job per endpoint, videos kept per account
func TestMedia(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.keys = []string{"alice-key", "bob-key"} })
	srv := sdcppServer(t)
	pool := h.publish("draw", "sd", "sdcpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "sd"}, srv.URL)
	h.inst.mu.Lock()
	h.inst.modes["draw-"+hostOf(srv)] = []string{"img_gen", "vid_gen"}
	h.inst.mu.Unlock()
	waitFor(t, "media capacity", func() bool {
		eps := h.store.Endpoints(pool, nil)
		n, ok := datalayer.Attribute[int](eps[0], datalayer.CollectorCapacity)
		return ok && n == 1
	})
	alice := []string{"Authorization", "Bearer alice-key"}
	r := h.do(http.MethodPost, "/v1/images/generations", `{"model":"draw","prompt":"a cat","size":"512x512"}`, alice...)
	if r.status != http.StatusOK || r.json(t)["data"].([]any)[0].(map[string]any)["b64_json"] != "aW1n" {
		t.Fatalf("image %d: %s", r.status, r.body)
	}
	if r.header.Get(requestcontrol.HeaderServed) != hostOf(srv) {
		t.Fatalf("served %q", r.header.Get(requestcontrol.HeaderServed))
	}
	id := r.header.Get(TraceHeader)
	waitFor(t, "image trace", func() bool {
		tr, ok, _ := h.g.Traces().Get(context.Background(), Viewer{All: true}, id)
		return ok && tr.GetFinishedAt() != nil && tr.GetProfile() == ConfigMedia
	})
	r = h.do(http.MethodPost, "/v1/videos", `{"model":"draw","prompt":"a cat running","seconds":1}`, alice...)
	if r.status != http.StatusAccepted {
		t.Fatalf("video %d: %s", r.status, r.body)
	}
	vid := r.json(t)["id"].(string)
	waitFor(t, "video done", func() bool {
		got := h.do(http.MethodGet, "/v1/videos/"+vid, "", alice...)
		return got.status == http.StatusOK && strings.Contains(string(got.body), `"status":"completed"`)
	})
	if got := h.do(http.MethodGet, "/v1/videos/"+vid+"/content", "", alice...); got.status != http.StatusOK || string(got.body) != "video" {
		t.Fatalf("content %d %q", got.status, got.body)
	}
	if got := h.do(http.MethodGet, "/v1/videos/"+vid, "", "Authorization", "Bearer bob-key"); got.status != http.StatusNotFound {
		t.Fatalf("bob reached alice's video: %d", got.status)
	}
	// The daemon keeps a video in a conversation by reading it here under the caller's own credential, so the bytes
	// never go to the browser and back, and a credential that could not download it cannot keep it either
	if data, err := h.g.VideoContent(context.Background(), http.Header{"Authorization": {"Bearer alice-key"}}, vid); err != nil || string(data) != "video" {
		t.Fatalf("alice keeps %q: %v", data, err)
	}
	if _, err := h.g.VideoContent(context.Background(), http.Header{"Authorization": {"Bearer bob-key"}}, vid); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("bob kept alice's video: %v", err)
	}
	if _, err := h.g.VideoContent(context.Background(), http.Header{}, vid); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("no credential kept a video: %v", err)
	}
	var list struct{ Data []json.RawMessage }
	json.Unmarshal(h.do(http.MethodGet, "/v1/videos", "", "Authorization", "Bearer bob-key").body, &list)
	if len(list.Data) != 0 {
		t.Fatalf("bob lists %d videos", len(list.Data))
	}
	if got := h.do(http.MethodPost, "/v1/chat/completions", `{"model":"draw","messages":[{"role":"user","content":"hi"}]}`, alice...); got.status < http.StatusBadRequest {
		t.Fatalf("a chat to a media pool answered %d", got.status)
	}
}

// A stable-diffusion.cpp server keeping the jobs it is sent and finishing each with a video of a set size
type sdRecorder struct {
	mu   sync.Mutex
	jobs []map[string]any
	// The video every job finishes with
	video []byte
	srv   *httptest.Server
}

func newSDRecorder(t *testing.T) *sdRecorder {
	t.Helper()
	s := &sdRecorder{video: []byte("video")}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && (r.URL.Path == sdcppImageJob || r.URL.Path == sdcppVideoJob):
			var job map[string]any
			json.NewDecoder(r.Body).Decode(&job)
			s.mu.Lock()
			s.jobs = append(s.jobs, job)
			s.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"`+strings.TrimPrefix(r.URL.Path, "/sdcpp/v1/")+`","status":"queued"}`)
		case r.URL.Path == sdcppJobs+"img_gen":
			io.WriteString(w, `{"id":"img_gen","status":"completed","result":{"output_format":"png","images":[{"index":0,"b64_json":"aW1n"}]}}`)
		case r.URL.Path == sdcppJobs+"vid_gen":
			s.mu.Lock()
			video := s.video
			s.mu.Unlock()
			io.WriteString(w, `{"id":"vid_gen","status":"completed","result":{"output_format":"webm","mime_type":"video/webm","fps":16,"frame_count":17,"b64_json":"`)
			enc := base64.NewEncoder(base64.StdEncoding, w)
			enc.Write(video)
			enc.Close()
			io.WriteString(w, `"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// The job the server was sent last
func (s *sdRecorder) last(t *testing.T) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.jobs) == 0 {
		t.Fatal("the runtime was sent no job")
	}
	return s.jobs[len(s.jobs)-1]
}

// Publishes a recorder as the media route draw, its launch setting the given params
func (h *harness) draws(t *testing.T, s *sdRecorder, params map[string]string) {
	t.Helper()
	pool := h.publish("draw", "sd", "sdcpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "sd"}, s.srv.URL)
	h.inst.mu.Lock()
	h.inst.modes["draw-"+hostOf(s.srv)] = []string{"img_gen", "vid_gen"}
	h.inst.params = map[string]map[string]string{"draw-" + hostOf(s.srv): params}
	h.inst.mu.Unlock()
	waitFor(t, "media capacity", func() bool {
		eps := h.store.Endpoints(pool, nil)
		n, ok := datalayer.Attribute[int](eps[0], datalayer.CollectorCapacity)
		return ok && n == 1
	})
}

// Starts a video and waits for it, answering its id
func (h *harness) video(t *testing.T, body string) string {
	t.Helper()
	r := h.do(http.MethodPost, "/v1/videos", body)
	if r.status != http.StatusAccepted {
		t.Fatalf("video %d: %s", r.status, r.body)
	}
	id := r.json(t)["id"].(string)
	waitFor(t, "video done", func() bool {
		got := h.do(http.MethodGet, "/v1/videos/"+id, "")
		if strings.Contains(string(got.body), `"status":"failed"`) {
			t.Fatalf("video failed: %s", got.body)
		}
		return got.status == http.StatusOK && strings.Contains(string(got.body), `"status":"completed"`)
	})
	return id
}

// A setting a request leaves out is left out of the job, so the runtime makes it at what its launch set, and no
// size, count, rate or length is turned down or changed for being outside a range
func TestMediaSendsOnlyWhatIsSet(t *testing.T) {
	h := newHarness(t)
	s := newSDRecorder(t)
	h.draws(t, s, map[string]string{"fps": "24"})
	shape := []string{"negative_prompt", "width", "height", "video_frames", "fps", "batch_count", "sample_params", "seed", "strength"}
	bare := func(job map[string]any) {
		t.Helper()
		for _, name := range shape {
			if v, set := job[name]; set {
				t.Fatalf("a request naming no %s sent %v for it: %v", name, v, job)
			}
		}
	}
	h.video(t, `{"model":"draw","prompt":"a cat"}`)
	bare(s.last(t))
	if r := h.do(http.MethodPost, "/v1/images/generations", `{"model":"draw","prompt":"a cat"}`); r.status != http.StatusOK {
		t.Fatalf("image %d: %s", r.status, r.body)
	}
	bare(s.last(t))

	// A length alone is counted in frames at the rate the launch set, and the rate itself stays the runtime's
	h.video(t, `{"model":"draw","prompt":"a cat","seconds":2}`)
	if job := s.last(t); job["video_frames"] != float64(48) || job["fps"] != nil {
		t.Fatalf("two seconds at a launch of 24 frames a second sent %v", job)
	}
	h.video(t, `{"model":"draw","prompt":"a cat","seconds":"2","fps":120}`)
	if job := s.last(t); job["video_frames"] != float64(240) || job["fps"] != float64(120) {
		t.Fatalf("two seconds at 120 frames a second sent %v", job)
	}
	h.video(t, `{"model":"draw","prompt":"a cat","frames":1000,"fps":1,"size":"8200x1000","steps":500}`)
	job := s.last(t)
	steps, _ := job["sample_params"].(map[string]any)
	if job["video_frames"] != float64(1000) || job["fps"] != float64(1) || job["width"] != float64(8200) || job["height"] != float64(1000) || steps["sample_steps"] != float64(500) {
		t.Fatalf("a long, wide, slow video sent %v", job)
	}
	if r := h.do(http.MethodPost, "/v1/images/generations", `{"model":"draw","prompt":"a cat","size":"1000x520","n":64}`); r.status != http.StatusOK {
		t.Fatalf("image %d: %s", r.status, r.body)
	}
	if job := s.last(t); job["width"] != float64(1000) || job["height"] != float64(520) || job["batch_count"] != float64(64) {
		t.Fatalf("sixty four images of 1000 by 520 sent %v", job)
	}
	// A width alone goes alone, the height staying the runtime's
	h.video(t, `{"model":"draw","prompt":"a cat","width":768,"negative_prompt":"blur"}`)
	if job := s.last(t); job["width"] != float64(768) || job["height"] != nil || job["negative_prompt"] != "blur" {
		t.Fatalf("a width alone sent %v", job)
	}
}

// A launch naming no frame rate plays at sd-server's own, which a length is counted at
func TestMediaLengthAtRuntimeRate(t *testing.T) {
	h := newHarness(t)
	s := newSDRecorder(t)
	h.draws(t, s, nil)
	h.video(t, `{"model":"draw","prompt":"a cat","seconds":1}`)
	if job := s.last(t); job["video_frames"] != float64(16) || job["fps"] != nil {
		t.Fatalf("one second at sd-server's own rate sent %v", job)
	}
}

// A length is counted at the frame rate the server lists for itself, which its model's recipe may set where its
// launch set none
func TestMediaLengthAtListedRate(t *testing.T) {
	h := newHarness(t)
	s := newSDRecorder(t)
	h.draws(t, s, nil)
	h.inst.mu.Lock()
	h.inst.defaults = map[string]map[string]map[string]int{"draw-" + hostOf(s.srv): {modeVideo: {"fps": 24}}}
	h.inst.mu.Unlock()
	h.video(t, `{"model":"draw","prompt":"a cat","seconds":1}`)
	if job := s.last(t); job["video_frames"] != float64(24) || job["fps"] != nil {
		t.Fatalf("one second at the rate the server lists sent %v", job)
	}
}

// The model list says what a media route makes of a request that leaves a setting out, as its servers listed it and
// under the names a request gives it, with the length a video's frames come to at its frame rate. A setting the
// route's servers differ on is left out, and servers that listed nothing leave only what the gateway counts with:
// one image, and the frame rate a length is counted at
func TestModelsListMediaDefaults(t *testing.T) {
	h := newHarness(t)
	one, two := sdcppServer(t), sdcppServer(t)
	h.publish("draw", "sd", "sdcpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "sd"}, one.URL, two.URL)
	first, second := "draw-"+hostOf(one), "draw-"+hostOf(two)
	h.inst.mu.Lock()
	h.inst.modes[first], h.inst.modes[second] = []string{modeImage, modeVideo}, []string{modeImage, modeVideo}
	h.inst.mu.Unlock()
	listed := func() map[string]map[string]float64 {
		t.Helper()
		var models struct {
			Data []struct {
				ID       string                        `json:"id"`
				Defaults map[string]map[string]float64 `json:"defaults"`
			} `json:"data"`
		}
		if err := json.Unmarshal(h.do(http.MethodGet, "/v1/models", "").body, &models); err != nil {
			t.Fatal(err)
		}
		for _, m := range models.Data {
			if m.ID == "draw" {
				return m.Defaults
			}
		}
		t.Fatal("draw is not listed")
		return nil
	}
	lists := func(defaults map[string]map[string]map[string]int) {
		h.inst.mu.Lock()
		h.inst.defaults = defaults
		h.inst.mu.Unlock()
	}
	if got := listed(); len(got["images"]) != 1 || got["images"]["n"] != 1 || len(got["videos"]) != 1 || got["videos"]["fps"] != 16 {
		t.Fatalf("servers that listed no defaults are listed with %v", got)
	}

	image := map[string]int{"width": 1024, "height": 768, "sample_steps": 28, "batch_count": 2}
	video := map[string]int{"width": 832, "height": 480, "sample_steps": 20, "video_frames": 33, "fps": 16}
	lists(map[string]map[string]map[string]int{first: {modeImage: image, modeVideo: video}, second: {modeImage: image, modeVideo: video}})
	got := listed()
	if im := got["images"]; len(im) != 4 || im["width"] != 1024 || im["height"] != 768 || im["steps"] != 28 || im["n"] != 2 {
		t.Fatalf("image defaults listed as %v", im)
	}
	if vid := got["videos"]; len(vid) != 6 || vid["width"] != 832 || vid["height"] != 480 || vid["steps"] != 20 || vid["frames"] != 33 || vid["fps"] != 16 || vid["seconds"] != 2.06 {
		t.Fatalf("video defaults listed as %v", vid)
	}

	// The second server makes images at another size and videos at another rate, so neither is one default of the route
	lists(map[string]map[string]map[string]int{
		first:  {modeImage: image, modeVideo: video},
		second: {modeImage: {"width": 512, "height": 768, "sample_steps": 28, "batch_count": 2}, modeVideo: {"width": 832, "height": 480, "sample_steps": 20, "video_frames": 33, "fps": 24}},
	})
	got = listed()
	if im := got["images"]; len(im) != 3 || im["width"] != 0 || im["height"] != 768 || im["steps"] != 28 || im["n"] != 2 {
		t.Fatalf("image defaults of servers that differ on width listed as %v", im)
	}
	if vid := got["videos"]; len(vid) != 4 || vid["fps"] != 0 || vid["seconds"] != 0 || vid["frames"] != 33 {
		t.Fatalf("video defaults of servers that differ on frame rate listed as %v", vid)
	}
}

// A video is kept whole however large the job's answer, past every size the gateway once stopped reading at
func TestMediaLargeVideo(t *testing.T) {
	if testing.Short() {
		t.Skip("makes a video of fifty megabytes")
	}
	h := newHarness(t)
	s := newSDRecorder(t)
	s.video = bytes.Repeat([]byte("nebu"), 50<<20/4)
	h.draws(t, s, nil)
	id := h.video(t, `{"model":"draw","prompt":"a long one"}`)
	got := h.do(http.MethodGet, "/v1/videos/"+id+"/content", "")
	if got.status != http.StatusOK || !bytes.Equal(got.body, s.video) {
		t.Fatalf("content answered %d with %d of %d bytes", got.status, len(got.body), len(s.video))
	}
}

// Every video stays until it is deleted or a day old, however many there are and whatever they weigh
func TestVideoStoreKeeps(t *testing.T) {
	store := newVideoStore()
	for i := range 100 {
		store.add(&video{id: fmt.Sprint("v", i), status: "completed", created: time.Now(), data: make([]byte, 1<<10)})
	}
	store.add(&video{id: "old", status: "completed", created: time.Now().Add(-videoKeep - time.Minute)})
	if got := len(store.list(Viewer{All: true})); got != 100 {
		t.Fatalf("the store lists %d of a hundred fresh videos", got)
	}
	if _, ok := store.get("old", Viewer{All: true}); ok {
		t.Fatal("a video past its day is still kept")
	}
}

// A disaggregated configuration without metric filters, prefill joining every request
const pdTest = `
plugins:
- type: ready-filter
  name: ready
- type: role-filter
  name: prefill-role
  parameters:
    role: prefill
- type: role-filter
  name: decode-role
  parameters:
    role: decode
- type: max-score-picker
  name: picker
- type: pd-profile-handler
  name: handler
  parameters:
    prefillProfile: prefill
    decodeProfile: decode
    threshold: 0
profiles:
- name: prefill
  plugins:
  - pluginRef: ready
  - pluginRef: prefill-role
  - pluginRef: picker
- name: decode
  plugins:
  - pluginRef: ready
  - pluginRef: decode-role
  - pluginRef: picker
profileHandler:
  pluginRef: handler
`

// A pool of prefill and decode seats relays the first round through the vLLM handoff
func TestRelayNIXL(t *testing.T) {
	h := newHarness(t, func(s *setup) {
		s.runtimes.api["nixl"] = v1.ApiFlavor_API_FLAVOR_OPENAI
		s.runtimes.handoff["nixl"] = estimate.HandoffNIXL
	})
	var mu sync.Mutex
	var prefilled, decoded map[string]any
	answer := `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"relayed"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
	prefill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		json.NewDecoder(r.Body).Decode(&prefilled)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.Replace(answer, `"usage"`, `"kv_transfer_params":{"remote_engine_id":"e1","remote_block_ids":[1,2]},"usage"`, 1))
	}))
	defer prefill.Close()
	decode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		json.NewDecoder(r.Body).Decode(&decoded)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, answer)
	}))
	defer decode.Close()
	ctx := context.Background()
	if _, err := h.mgr.PutSchedulerConfig(ctx, &v1.SchedulerConfig{Name: "pdtest", Spec: &v1.SchedulerConfigSpec{Yaml: pdTest}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "pd configuration hosted", func() bool { _, ok := h.g.hosting.get("pdtest"); return ok })
	owner := pools.OwnerRef{Kind: pools.OwnerFormation, ID: "f1"}
	mem := pools.Membership{Model: key("pd"), Runtime: "nixl", Protocol: datalayer.AppProtocolHTTP, Concurrency: 4, SchedulerConfig: "pdtest", Metrics: &v1.MetricNames{HealthPath: "/health"}}
	pa, _ := datalayer.ParseAddress(hostOf(prefill))
	da, _ := datalayer.ParseAddress(hostOf(decode))
	if err := h.mgr.Publish(ctx, owner, mem, []pools.Published{
		{InstanceID: "p1", NodeID: testNode, Address: pa, Role: datalayer.RolePrefill, Ready: true},
		{InstanceID: "d1", NodeID: testNode, Address: da, Role: datalayer.RoleDecode, Ready: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.NameRoute(ctx, owner, "chat", pools.RouteSpec{ServedName: "m"}); err != nil {
		t.Fatal(err)
	}
	r := h.do(http.MethodPost, "/v1/chat/completions", chatBody)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), "relayed") || r.header.Get(requestcontrol.HeaderServed) != hostOf(decode) {
		t.Fatalf("status %d served %q: %s", r.status, r.header.Get(requestcontrol.HeaderServed), r.body)
	}
	mu.Lock()
	defer mu.Unlock()
	pkv, _ := prefilled["kv_transfer_params"].(map[string]any)
	dkv, _ := decoded["kv_transfer_params"].(map[string]any)
	if prefilled["max_tokens"] != float64(1) || pkv["do_remote_decode"] != true || dkv["do_remote_prefill"] != true || dkv["remote_engine_id"] != "e1" {
		t.Fatalf("prefill got %v, decode got %v", prefilled, decoded)
	}
	id := r.header.Get(TraceHeader)
	waitFor(t, "relay trace", func() bool {
		tr, ok, _ := h.g.Traces().Get(ctx, Viewer{All: true}, id)
		return ok && tr.GetFinishedAt() != nil && tr.GetRelay() == relayBoth && len(tr.GetSeats()) == 2
	})
}

// Records slot file moves and drops a relay asks of the mesh
type slotPeers struct {
	mu    sync.Mutex
	moves []string
	drops []string
}

func (p *slotPeers) Self() string { return testNode }

func (p *slotPeers) Dial(context.Context, string) (string, *http.Client, error) {
	return "", nil, io.EOF
}

func (p *slotPeers) MoveSlotTo(_ context.Context, formation, to, from, file string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.moves = append(p.moves, formation+":"+from+">"+to+":"+file)
	return nil
}

func (p *slotPeers) DropSlotOn(_ context.Context, node, formation, file string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drops = append(p.drops, node+":"+formation+":"+file)
	return nil
}

// Publishes a prefill and a decode seat of one formation under the disaggregated test configuration
func (h *harness) seats(runtime string, prefill, decode string, prefillLabels map[string]string) {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.mgr.PutSchedulerConfig(ctx, &v1.SchedulerConfig{Name: "pdtest", Spec: &v1.SchedulerConfigSpec{Yaml: pdTest}}); err != nil {
		h.t.Fatal(err)
	}
	waitFor(h.t, "pd configuration hosted", func() bool { _, ok := h.g.hosting.get("pdtest"); return ok })
	owner := pools.OwnerRef{Kind: pools.OwnerFormation, ID: "f1"}
	mem := pools.Membership{Model: key("pd"), Runtime: runtime, Protocol: datalayer.AppProtocolHTTP, Concurrency: 2, SchedulerConfig: "pdtest", Metrics: &v1.MetricNames{HealthPath: "/health"}}
	pa, _ := datalayer.ParseAddress(prefill)
	da, _ := datalayer.ParseAddress(decode)
	if err := h.mgr.Publish(ctx, owner, mem, []pools.Published{
		{InstanceID: "p1", NodeID: testNode, Address: pa, Role: datalayer.RolePrefill, Ready: true, Labels: prefillLabels},
		{InstanceID: "d1", NodeID: testNode, Address: da, Role: datalayer.RoleDecode, Ready: true},
	}); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.mgr.NameRoute(ctx, owner, "chat", pools.RouteSpec{ServedName: "m"}); err != nil {
		h.t.Fatal(err)
	}
}

// Records every request a seat gets by path and answers a chat completion
type seat struct {
	mu    sync.Mutex
	paths []string
	body  []map[string]any
	srv   *httptest.Server
}

func newSeat(t *testing.T) *seat {
	s := &seat{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.paths, s.body = append(s.paths, r.URL.RequestURI()), append(s.body, body)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"seated"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *seat) got() ([]string, []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...), append([]map[string]any(nil), s.body...)
}

// The llama.cpp relay answers from the decode seat at once and warms a decode slot through save, move and restore
func TestRelaySlotWarm(t *testing.T) {
	peers := &slotPeers{}
	h := newHarness(t, func(s *setup) {
		s.peers = peers
		s.runtimes.api["llamaslot"] = v1.ApiFlavor_API_FLAVOR_OPENAI
		s.runtimes.handoff["llamaslot"] = estimate.HandoffLlamaSlot
	})
	prefill, decode := newSeat(t), newSeat(t)
	h.seats("llamaslot", hostOf(prefill.srv), hostOf(decode.srv), nil)
	r := h.do(http.MethodPost, "/v1/chat/completions", chatBody)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), "seated") || r.header.Get(requestcontrol.HeaderServed) != hostOf(decode.srv) {
		t.Fatalf("status %d served %q: %s", r.status, r.header.Get(requestcontrol.HeaderServed), r.body)
	}
	waitFor(t, "slot restored on the decode seat", func() bool {
		paths, _ := decode.got()
		return len(paths) == 2 && strings.Contains(paths[1], "action=restore")
	})
	paths, bodies := prefill.got()
	if len(paths) != 2 || paths[0] != "/v1/chat/completions" || bodies[0]["max_tokens"] != float64(1) || bodies[0]["cache_prompt"] != true || !strings.Contains(paths[1], "action=save") {
		t.Fatalf("prefill seat got %v %v", paths, bodies)
	}
	peers.mu.Lock()
	defer peers.mu.Unlock()
	if len(peers.moves) != 1 || len(peers.drops) != 1 {
		t.Fatalf("moves %v drops %v", peers.moves, peers.drops)
	}
	id := r.header.Get(TraceHeader)
	waitFor(t, "warm trace", func() bool {
		tr, ok, _ := h.g.Traces().Get(context.Background(), Viewer{All: true}, id)
		return ok && tr.GetFinishedAt() != nil && tr.GetRelay() == relayWarm
	})
}

// The SGLang relay sends both seats the request at once with the prefill seat's bootstrap address and one room
func TestRelayBootstrap(t *testing.T) {
	h := newHarness(t, func(s *setup) {
		s.runtimes.api["sgpd"] = v1.ApiFlavor_API_FLAVOR_OPENAI
		s.runtimes.handoff["sgpd"] = estimate.HandoffSGLangBootstrap
	})
	prefill, decode := newSeat(t), newSeat(t)
	h.seats("sgpd", hostOf(prefill.srv), hostOf(decode.srv), map[string]string{LabelBootstrapPort: "8998"})
	r := h.do(http.MethodPost, "/v1/chat/completions", chatBody)
	if r.status != http.StatusOK || r.header.Get(requestcontrol.HeaderServed) != hostOf(decode.srv) {
		t.Fatalf("status %d served %q: %s", r.status, r.header.Get(requestcontrol.HeaderServed), r.body)
	}
	_, pb := prefill.got()
	_, db := decode.got()
	if len(pb) != 1 || len(db) != 1 || pb[0]["bootstrap_room"] != db[0]["bootstrap_room"] || pb[0]["bootstrap_port"] != float64(8998) || db[0]["bootstrap_host"] != "127.0.0.1" || pb[0]["stream"] != false {
		t.Fatalf("prefill got %v, decode got %v", pb, db)
	}
}
