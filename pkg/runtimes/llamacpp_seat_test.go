package runtimes

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestLlamaCppStageCommand(t *testing.T) {
	rt := LlamaCpp{}
	cache := filepath.Join(t.TempDir(), "f1")
	seat := &v1.SeatSpec{FormationId: "f1", Shape: v1.Shape_SHAPE_CHAIN, Role: RoleStage, Rank: 1, CacheDir: cache, Address: "10.0.0.2", Port: 50052}
	facts := map[string]string{factRPC: "/bin/rpc-server", "devices": "CUDA0,CUDA1"}
	params, err := Resolve(rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := Launch{Name: "m/stage1", Params: params, Host: "127.0.0.1", Port: 5005, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu("GPU-1", "1")}, Seat: seat, InstallRecord: recorded(facts)}
	cmd, err := rt.LaunchSeat(in)
	if err != nil {
		t.Fatal(err)
	}
	cores := strconv.Itoa(runtime.NumCPU())
	// The one pinned device is the first CUDA renumbers, whatever its host index
	if cmd.Command != "/bin/rpc-server" || strings.Join(cmd.Args, " ") != "-H 127.0.0.1 -p 5005 -c -d CUDA0 -t "+cores {
		t.Fatalf("stage %s %v", cmd.Command, cmd.Args)
	}
	if cmd.Env["LLAMA_CACHE"] != cache || cmd.Env["CUDA_VISIBLE_DEVICES"] != "GPU-1" || cmd.Env["GGML_CUDA_DISABLE_GRAPHS"] != "" || cmd.Params["threads"] != cores || cmd.Params["port"] != "5005" {
		t.Fatalf("stage env %v params %v", cmd.Env, cmd.Params)
	}
	if info, err := os.Stat(cache); err != nil || !info.IsDir() {
		t.Fatal("the cache directory is made for the tensors the head streams")
	}
	// A thread count the params set, the graph workaround a triage fix sets, and the mesh address when exposed.
	params["threads"], params["cuda_disable_graphs"] = int64(6), true
	seat.Exposed = true
	cmd, err = rt.LaunchSeat(in)
	if err != nil {
		t.Fatal(err)
	}
	if line := strings.Join(cmd.Args, " "); line != "-H 10.0.0.2 -p 50052 -c -d CUDA0 -t 6" || cmd.Env["GGML_CUDA_DISABLE_GRAPHS"] != "1" {
		t.Fatalf("exposed stage %s %v", line, cmd.Env)
	}
	// A CPU only stage serves the CPU backend.
	in.Devices = []*v1.Device{{Id: "cpu", Kind: v1.DeviceKind_DEVICE_KIND_CPU}}
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "-d CPU") {
		t.Fatalf("cpu stage %v %v", cmd, err)
	}
	in.InstallRecord = recorded(map[string]string{})
	if _, err := rt.LaunchSeat(in); err == nil || !strings.Contains(err.Error(), "no rpc server") {
		t.Fatalf("no rpc server: %v", err)
	}
	in.InstallRecord, seat.CacheDir = recorded(facts), ""
	if _, err := rt.LaunchSeat(in); err == nil || !strings.Contains(err.Error(), "cache directory") {
		t.Fatalf("no cache dir: %v", err)
	}
}

func TestLlamaCppChainHead(t *testing.T) {
	rt := LlamaCpp{}
	facts := map[string]string{factRPC: "/bin/rpc-server", factRPCFlag: "--rpc", factFitFlag: "--fit", "devices": "CUDA0"}
	params, err := Resolve(rt, map[string]string{"n_ctx": "8192"})
	if err != nil {
		t.Fatal(err)
	}
	// Peers arrive in any order; the stages take the rpc list in rank order, their devices first.
	// The plan's layer counts follow the device list: stage a holds layers 0-29 over two devices,
	// stage b layers 30-59, the head layers 60-79 and the output.
	seat := &v1.SeatSpec{FormationId: "f1", Shape: v1.Shape_SHAPE_CHAIN, Role: RoleHead, Rank: 0, Count: 3, LayerFrom: 60, LayerTo: 80,
		Devices:      []string{"a/GPU-a0", "a/GPU-a1", "b/GPU-b0", "GPU-h0"},
		DeviceBytes:  []uint64{10 << 30, 20 << 30, 30 << 30, 40 << 30},
		DeviceLayers: []uint32{10, 20, 30, 20},
		Peers: []*v1.SeatPeer{
			{NodeId: "b", Role: RoleStage, Rank: 2, Address: "10.0.0.3:50052", Devices: 1, LayerFrom: 30, LayerTo: 60},
			{NodeId: "a", Role: RoleStage, Rank: 1, Address: "10.0.0.2:50052", Devices: 2, LayerFrom: 0, LayerTo: 30},
		}}
	in := Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu("GPU-h0", "0")}, Descriptor: layered(80), Seat: seat, InstallRecord: recorded(facts)}
	cmd, err := rt.LaunchSeat(in)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		"--model /w.gguf --host 127.0.0.1 --port 9",
		"--device RPC0,RPC1,RPC2,CUDA0",
		"--n-gpu-layers 81",
		"--rpc 10.0.0.2:50052,10.0.0.3:50052",
		"--tensor-split 10,20,30,21",
		"--fit off",
		"--log-verbosity 4",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %s in %s", want, line)
		}
	}
	louder, err := Resolve(rt, map[string]string{"n_ctx": "8192", "log_verbosity": "5"})
	if err != nil {
		t.Fatal(err)
	}
	in.Params = louder
	if cmd, err := rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--log-verbosity 5") {
		t.Fatalf("a head set above the buffer level keeps its level: %v %v", cmd, err)
	}
	in.Params = params
	if strings.Contains(line, "10737418240") {
		t.Fatalf("the split carries layer counts, not bytes: %s", line)
	}
	if cmd.Params["rpc"] != "10.0.0.2:50052,10.0.0.3:50052" || cmd.Params["tensor_split"] != "10,20,30,21" || cmd.Params["n_gpu_layers"] != "81" || cmd.Params["device"] != "RPC0,RPC1,RPC2,CUDA0" {
		t.Fatalf("params %v", cmd.Params)
	}
	// llama-server resolves --device as it parses it, so the rpc list comes first.
	if rpc, dev := strings.Index(line, "--rpc "), strings.Index(line, "--device "); rpc < 0 || dev < 0 || rpc > dev {
		t.Fatalf("--rpc at %d, --device at %d in %s", rpc, dev, line)
	}
	if cmd.Env["LLAMA_ARG_FIT"] != "off" {
		t.Fatalf("fitting stays off through the environment: %v", cmd.Env)
	}
	// A build whose help lists no --fit still gets fitting turned off through the environment.
	in.InstallRecord = recorded(map[string]string{factRPC: "/bin/rpc-server", factRPCFlag: "--rpc", "devices": "CUDA0"})
	if cmd, err = rt.LaunchSeat(in); err != nil || strings.Contains(strings.Join(cmd.Args, " "), "--fit") || cmd.Env["LLAMA_ARG_FIT"] != "off" {
		t.Fatalf("no fit flag %v %v", cmd, err)
	}
	in.InstallRecord = recorded(facts)
	// The head's own devices follow the plan's order, each named by its place in the visible list the seat pins.
	in.Devices = []*v1.Device{gpu("GPU-h1", "1"), gpu("GPU-h0", "0")}
	seat.Devices = []string{"a/GPU-a0", "a/GPU-a1", "b/GPU-b0", "GPU-h0", "GPU-h1"}
	seat.DeviceBytes = []uint64{1, 2, 3, 4, 5}
	seat.DeviceLayers = []uint32{10, 20, 30, 8, 12}
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--device RPC0,RPC1,RPC2,CUDA1,CUDA0 ") || !strings.Contains(strings.Join(cmd.Args, " "), "--tensor-split 10,20,30,8,13 ") || cmd.Env["CUDA_VISIBLE_DEVICES"] != "GPU-h1,GPU-h0" {
		t.Fatalf("own device order %v %v", cmd, err)
	}
	// A head without an accelerator lists the stages' devices alone, and the output lands on the
	// last of them.
	in.Devices = nil
	seat.Devices, seat.DeviceBytes, seat.DeviceLayers = []string{"a/GPU-a0", "a/GPU-a1", "b/GPU-b0"}, []uint64{1, 2, 3}, []uint32{10, 20, 50}
	seat.LayerFrom, seat.LayerTo = 80, 80
	seat.Peers[0].LayerTo = 80
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--device RPC0,RPC1,RPC2 ") || !strings.Contains(strings.Join(cmd.Args, " "), "--tensor-split 10,20,51 ") {
		t.Fatalf("cpu head %v %v", cmd, err)
	}
	cases := []struct {
		name string
		edit func()
		want string
	}{
		{"counts", func() { seat.DeviceLayers = []uint32{1, 2} }, "2 device layer counts for 3 devices"},
		{"stage layers", func() { seat.DeviceLayers = []uint32{20, 20, 40} }, "puts 40 layers on the devices of stage 1 on a, which holds 30"},
		{"head layers", func() { seat.LayerFrom, seat.LayerTo = 70, 80 }, "puts 0 layers on this node's devices and the head holds 10"},
		{"layer total", func() { seat.Peers[0].LayerTo = 70; seat.DeviceLayers = []uint32{10, 20, 40} }, "sum to 70 and the model has 80 layers"},
		{"unqualified stage device", func() { seat.Devices = []string{"GPU-a0", "a/GPU-a1", "b/GPU-b0"} }, "stage 1 on a exposes 2 devices"},
		{"stage short", func() { seat.Devices = []string{"a/GPU-a0", "a/GPU-a1"}; seat.DeviceBytes = []uint64{1, 2} }, "stage 2 on b exposes 1 devices"},
		{"unknown own device", func() {
			seat.Devices = []string{"a/GPU-a0", "a/GPU-a1", "b/GPU-b0", "GPU-x"}
			seat.DeviceBytes = []uint64{1, 2, 3, 4}
		}, "device GPU-x after the stages' devices"},
		{"cpu in the split", func() {
			in.Devices = []*v1.Device{{Id: "cpu", Kind: v1.DeviceKind_DEVICE_KIND_CPU}}
			seat.Devices = []string{"a/GPU-a0", "a/GPU-a1", "b/GPU-b0", "cpu"}
			seat.DeviceBytes = []uint64{1, 2, 3, 4}
		}, "CPU cpu cannot be included in the head's tensor split"},
		{"no layers", func() { in.Descriptor = layered(0) }, "counts no layers"},
		{"no stages", func() { seat.Peers = nil }, "no stage peers"},
		{"stage without devices", func() { seat.Peers[1].Devices = 0 }, "exposes no device"},
	}
	for _, c := range cases {
		in.Devices, in.Descriptor, in.InstallRecord = nil, layered(80), recorded(facts)
		seat.Devices, seat.DeviceBytes, seat.DeviceLayers = []string{"a/GPU-a0", "a/GPU-a1", "b/GPU-b0"}, []uint64{1, 2, 3}, []uint32{10, 20, 50}
		seat.LayerFrom, seat.LayerTo = 80, 80
		seat.Peers = []*v1.SeatPeer{{NodeId: "b", Role: RoleStage, Rank: 2, Address: "10.0.0.3:50052", Devices: 1, LayerFrom: 30, LayerTo: 80}, {NodeId: "a", Role: RoleStage, Rank: 1, Address: "10.0.0.2:50052", Devices: 2, LayerFrom: 0, LayerTo: 30}}
		c.edit()
		if _, err := rt.LaunchSeat(in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestLlamaCppDraftHead(t *testing.T) {
	rt := LlamaCpp{}
	facts := map[string]string{factRPC: "/bin/rpc-server", factRPCFlag: "--rpc", factDraftDevice: "--spec-draft-device", factDraftModel: "--spec-draft-model", factDraftMax: "--spec-draft-n-max", "devices": "CUDA0"}
	params, _ := Resolve(rt, map[string]string{"draft_max": "4"})
	seat := &v1.SeatSpec{FormationId: "f1", Shape: v1.Shape_SHAPE_DRAFT, Role: RoleHead, Rank: 0, Count: 2, Peers: []*v1.SeatPeer{{NodeId: "a", Role: RoleStage, Rank: 1, Address: "10.0.0.2:50052", Devices: 1}}}
	in := Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu("GPU-h0", "0")}, Descriptor: layered(32), Seat: seat, InstallRecord: recorded(facts), Draft: "/d.gguf"}
	cmd, err := rt.LaunchSeat(in)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(cmd.Args, " ")
	if !strings.HasSuffix(line, "--rpc 10.0.0.2:50052") || !strings.Contains(line, "--spec-draft-model /d.gguf") || !strings.Contains(line, "--spec-draft-device RPC0") || !strings.Contains(line, "--spec-draft-n-max 4") || strings.Contains(line, "--draft-max") || strings.Contains(line, "--tensor-split") || cmd.Env["LLAMA_ARG_FIT"] != "off" {
		t.Fatalf("draft head %s", line)
	}
	if cmd.Params["draft_device"] != "RPC0" || cmd.Params["draft_model"] != "/d.gguf" || cmd.Params["rpc"] != "10.0.0.2:50052" || !strings.Contains(line, "--log-verbosity 4") {
		t.Fatalf("params %v in %s", cmd.Params, line)
	}
	// An unset method drafts plainly, and a set one is passed as set
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--spec-type draft-simple") || cmd.Params["spec_type"] != "draft-simple" {
		t.Fatalf("draft head method %v %v", cmd, err)
	}
	mtp, _ := Resolve(rt, map[string]string{"spec_type": "draft-mtp"})
	in.Params = mtp
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--spec-type draft-mtp") {
		t.Fatalf("mtp in a draft formation: %v %v", cmd, err)
	}
	in.Params = params
	in.Draft = ""
	if _, err := rt.LaunchSeat(in); err == nil || !strings.Contains(err.Error(), "draft model's weights") {
		t.Fatalf("no draft: %v", err)
	}
	// A build whose help was not read gets the newest spellings
	in.Draft, in.InstallRecord = "/d.gguf", recorded(map[string]string{factRPC: "/bin/rpc-server"})
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.HasSuffix(strings.Join(cmd.Args, " "), "--rpc 10.0.0.2:50052") || !strings.Contains(strings.Join(cmd.Args, " "), "--spec-draft-model /d.gguf") || !strings.Contains(strings.Join(cmd.Args, " "), "--spec-draft-device RPC0") {
		t.Fatalf("unprobed draft flags: %v %v", cmd, err)
	}
}

// Speculative settings render as set, in the spelling the build's help listed or the newest one,
// and llama-server judges them
func TestLlamaCppSpeculative(t *testing.T) {
	rt := LlamaCpp{}
	var choices []string
	for _, p := range rt.Params() {
		if p.GetName() == "spec_type" {
			choices = p.GetChoices()
		}
	}
	for _, want := range []string{"none", "draft-simple", "draft-eagle3", "draft-mtp", "draft-dflash", "draft-dspark", "ngram-simple", "ngram-map-k", "ngram-map-k4v", "ngram-mod", "ngram-cache"} {
		if !slices.Contains(choices, want) {
			t.Fatalf("the method choices lack %s: %v", want, choices)
		}
	}
	modern := map[string]string{factDraftModel: "--spec-draft-model", factDraftMax: "--spec-draft-n-max", factDraftMin: "--spec-draft-n-min", factDraftPMin: "--spec-draft-p-min", factDraftLayers: "--spec-draft-ngl", factDraftDevice: "--spec-draft-device", factDraftCacheK: "--spec-draft-type-k"}
	legacy := map[string]string{factDraftModel: "--model-draft", factDraftMax: "--draft-max", factDraftLayers: "--n-gpu-layers-draft", factDraftCPUMoE: "--cpu-moe-draft"}
	plain := layered(4)
	for _, c := range []struct {
		name      string
		overrides map[string]string
		facts     map[string]string
		want      string
	}{
		{name: "nothing set", facts: modern, want: ""},
		{name: "mtp heads in the model", overrides: map[string]string{"spec_type": "draft-mtp"}, facts: modern, want: "--spec-type draft-mtp"},
		{name: "mtp heads with a limit", overrides: map[string]string{"spec_type": "draft-mtp", "draft_max": "2"}, facts: modern, want: "--spec-type draft-mtp --spec-draft-n-max 2"},
		{name: "mtp head file", overrides: map[string]string{"spec_type": "draft-mtp", "draft_model": "/mtp.gguf"}, facts: modern, want: "--spec-type draft-mtp --spec-draft-model /mtp.gguf"},
		{name: "eagle heads with a floor", overrides: map[string]string{"spec_type": "draft-eagle3", "draft_model": "/e.gguf", "draft_min": "2", "draft_p_min": "0.5"}, facts: modern, want: "--spec-type draft-eagle3 --spec-draft-model /e.gguf --spec-draft-n-min 2 --spec-draft-p-min 0.5"},
		{name: "draft placement", overrides: map[string]string{"draft_model": "/d.gguf", "draft_layers": "all", "draft_device": "CUDA1", "draft_cache_type_k": "q8_0"}, facts: modern, want: "--spec-draft-model /d.gguf --spec-draft-ngl all --spec-draft-device CUDA1 --spec-draft-type-k q8_0"},
		{name: "legacy draft placement", overrides: map[string]string{"draft_model": "/d.gguf", "draft_layers": "20", "draft_cpu_moe": "true"}, facts: legacy, want: "--model-draft /d.gguf --n-gpu-layers-draft 20 --cpu-moe-draft"},
		{name: "draft method without a draft", overrides: map[string]string{"spec_type": "draft-simple"}, facts: modern, want: "--spec-type draft-simple"},
		{name: "limit without a method", overrides: map[string]string{"draft_max": "4"}, facts: modern, want: "--spec-draft-n-max 4"},
		{name: "mtp with the draft cleared", overrides: map[string]string{"spec_type": "draft-mtp", "draft_model": None}, facts: modern, want: "--spec-type draft-mtp"},
		{name: "draft model", overrides: map[string]string{"spec_type": "draft-simple", "draft_model": "/draft.gguf"}, facts: modern, want: "--spec-type draft-simple --spec-draft-model /draft.gguf"},
		{name: "draft model with a limit", overrides: map[string]string{"spec_type": "draft-simple", "draft_model": "/draft.gguf", "draft_max": "9"}, facts: modern, want: "--spec-type draft-simple --spec-draft-model /draft.gguf --spec-draft-n-max 9"},
		{name: "draft model with the method left to llama.cpp", overrides: map[string]string{"draft_model": "/draft.gguf"}, facts: modern, want: "--spec-draft-model /draft.gguf"},
		{name: "none beside a draft", overrides: map[string]string{"spec_type": "none", "draft_model": "/draft.gguf"}, facts: modern, want: "--spec-type none --spec-draft-model /draft.gguf"},
		{name: "none alone", overrides: map[string]string{"spec_type": "none"}, facts: modern, want: "--spec-type none"},
		{name: "legacy draft model", overrides: map[string]string{"spec_type": "draft-simple", "draft_model": "/draft.gguf"}, facts: legacy, want: "--spec-type draft-simple --model-draft /draft.gguf"},
		{name: "ngram", overrides: map[string]string{"spec_type": "ngram-mod"}, facts: modern, want: "--spec-type ngram-mod"},
		{name: "a method the suggestions lack", overrides: map[string]string{"spec_type": "draft-future", "draft_model": "/e.gguf"}, facts: modern, want: "--spec-type draft-future --spec-draft-model /e.gguf"},
		{name: "legacy limit", overrides: map[string]string{"draft_model": "/draft.gguf", "draft_max": "5"}, facts: legacy, want: "--model-draft /draft.gguf --draft-max 5"},
		{name: "unprobed flags", overrides: map[string]string{"draft_model": "/draft.gguf", "draft_max": "2"}, facts: map[string]string{}, want: "--spec-draft-model /draft.gguf --spec-draft-n-max 2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			params, err := Resolve(rt, c.overrides)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := rt.Launch(Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, Descriptor: plain, InstallRecord: recorded(c.facts)})
			if err != nil {
				t.Fatal(err)
			}
			line := strings.Join(cmd.Args, " ")
			if c.want == "" {
				if strings.Contains(line, "spec") || strings.Contains(line, "draft") || cmd.Params["spec_type"] != "" || cmd.Params["draft_max"] != "" {
					t.Fatalf("speculative flags with nothing set: %s %v", line, cmd.Params)
				}
				return
			}
			if !strings.HasSuffix(strings.TrimSuffix(line, " --cache-prompt"), c.want) {
				t.Fatalf("want %q at the end of %s", c.want, line)
			}
			if c.overrides["draft_max"] != "" && cmd.Params["draft_max"] != c.overrides["draft_max"] {
				t.Fatalf("draft limit %v", cmd.Params)
			}
			if c.overrides["spec_type"] != "" && cmd.Params["spec_type"] != c.overrides["spec_type"] {
				t.Fatalf("method %v", cmd.Params)
			}
		})
	}
}

func TestLlamaCppContextLeftToTheRuntime(t *testing.T) {
	rt := LlamaCpp{}
	params, err := Resolve(rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := rt.Launch(Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}})
	if err != nil || strings.Contains(strings.Join(cmd.Args, " "), "--ctx-size") || cmd.Params["n_ctx"] != "" {
		t.Fatalf("an auto context passes no --ctx-size: %v %v", cmd, err)
	}
	read := rt.Policy().Deferred["n_ctx"]
	if read == nil {
		t.Fatal("llama.cpp picks an auto context itself")
	}
	lines := []string{
		"0.10.000.000 D llama_context: n_ctx                 = 2097152",
		"0.15.439.393 I llama_context: n_ctx_seq             = 1048576",
		"0.15.439.393 I llama_context: n_ctx                 = 1048576",
		"0.16.100.000 I llama_context: n_ctx                 = 1048576",
	}
	if v, ok := read(lines); !ok || v != "1048576" {
		t.Fatalf("context from the log %q %v", v, ok)
	}
	if v, ok := read([]string{"llama_new_context_with_model: n_ctx      = 8192"}); !ok || v != "8192" {
		t.Fatalf("older builds %q %v", v, ok)
	}
	capping := "0.00.227.075 W srv    load_model: the slot context (256) exceeds the training context of the model (128) - capping"
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"a shared pool", []string{"0.00.227.866 I srv    load_model: initializing, n_slots = 4, n_ctx_slot = 8192, kv_unified = 'true'"}, "8192"},
		{"a shared pool capped per slot", []string{capping, "0.00.227.866 I srv    load_model: initializing, n_slots = 4, n_ctx_slot = 128, kv_unified = 'true'"}, "256"},
		{"split slots", []string{"0.00.227.866 I srv    load_model: initializing, n_slots = 2, n_ctx_slot = 4096, kv_unified = 'false'"}, "8192"},
		{"split slots capped", []string{capping, "0.00.227.866 I srv    load_model: initializing, n_slots = 3, n_ctx_slot = 128, kv_unified = 'false'"}, "768"},
	} {
		if v, ok := read(c.lines); !ok || v != c.want {
			t.Fatalf("%s at the info level read %q %v, want %s", c.name, v, ok, c.want)
		}
	}
	for _, lines := range [][]string{
		{"srv          init: initializing slots, n_slots = 4"},
		{"I srv    load_model: initializing, n_slots = 4, n_ctx_slot = 128"},
		{"I srv    load_model: initializing, n_slots = 0, n_ctx_slot = 128, kv_unified = 'true'"},
	} {
		if v, ok := read(lines); ok {
			t.Fatalf("a slot line without its slots, their context and whether they share a pool read %q", v)
		}
	}
	if _, ok := read([]string{"llama_context: n_ctx_train = 4096", "n_ctx = 12"}); ok {
		t.Fatal("only the context line counts")
	}
}

func TestLlamaCppRelayAndReplicaSeats(t *testing.T) {
	rt := LlamaCpp{}
	facts := map[string]string{factSlotSave: "--slot-save-path", factSlotsFlag: "--slots"}
	params, _ := Resolve(rt, nil)
	slots := filepath.Join(t.TempDir(), "slots", "f1")
	seat := &v1.SeatSpec{FormationId: "f1", Shape: v1.Shape_SHAPE_RELAY, Role: RolePrefill, Rank: 0, Count: 2, SlotDir: slots, Address: "10.0.0.1", Port: 7000}
	in := Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, Seat: seat, InstallRecord: recorded(facts)}
	cmd, err := rt.LaunchSeat(in)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(cmd.Args, " ")
	if !strings.HasPrefix(line, "--model /w.gguf --host 127.0.0.1 --port 9") || !strings.HasSuffix(line, "--slot-save-path "+slots) || !strings.Contains(line, " --slots ") || cmd.Params["slot_save_path"] != slots || cmd.Params["slots"] != "on" {
		t.Fatalf("relay %s %v", line, cmd.Params)
	}
	if info, err := os.Stat(slots); err != nil || !info.IsDir() {
		t.Fatal("the slot directory is made")
	}
	seat.Exposed = true
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.HasPrefix(strings.Join(cmd.Args, " "), "--model /w.gguf --host 10.0.0.1 --port 7000") {
		t.Fatalf("exposed relay %v %v", cmd, err)
	}
	seat.SlotDir = ""
	if _, err := rt.LaunchSeat(in); err == nil || !strings.Contains(err.Error(), "slot directory") {
		t.Fatalf("no slot dir: %v", err)
	}
	// A build whose help was not read gets the flag's one spelling
	seat.SlotDir, in.InstallRecord = slots, recorded(nil)
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--slot-save-path "+slots) {
		t.Fatalf("unprobed slot flag: %v %v", cmd, err)
	}
	replica := &v1.SeatSpec{FormationId: "f1", Shape: v1.Shape_SHAPE_REPLICAS, Role: RoleReplica, Address: "10.0.0.1", Port: 7000, Exposed: true}
	in.Seat = replica
	if cmd, err = rt.LaunchSeat(in); err != nil || !strings.HasPrefix(strings.Join(cmd.Args, " "), "--model /w.gguf --host 10.0.0.1 --port 7000") {
		t.Fatalf("replica %v %v", cmd, err)
	}
	if _, err := rt.LaunchSeat(Launch{}); err == nil {
		t.Fatal("no seat block")
	}
}

// A load mode is rendered on every llama-server command as the install spells it, the mode itself
// on a build with --load-mode and the older flags each mode stood for before
func TestLlamaCppLoadMode(t *testing.T) {
	rt := LlamaCpp{}
	launch := func(mode string, facts map[string]string) string {
		params, err := Resolve(rt, map[string]string{"load_mode": mode})
		if err != nil {
			t.Fatal(err)
		}
		cmd, err := rt.Launch(Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, InstallRecord: recorded(facts)})
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Params["load_mode"] != mode {
			t.Fatalf("mode %s emitted as %v", mode, cmd.Params)
		}
		return strings.Join(cmd.Args, " ")
	}
	modern := map[string]string{factLoadMode: "--load-mode"}
	legacy := map[string]string{factLoadMode: "--direct-io", factNoMmap: "--no-mmap", factMlock: "--mlock"}
	legacyNoDIO := map[string]string{factNoMmap: "--no-mmap", factMlock: "--mlock"}
	for _, c := range []struct {
		mode  string
		facts map[string]string
		want  string
	}{
		{"dio", modern, " --load-mode dio"},
		{"mlock", modern, " --load-mode mlock"},
		{"dio", nil, " --load-mode dio"},
		{"dio", legacy, " --direct-io"},
		{"none", legacy, " --no-mmap"},
		{"mlock", legacy, " --no-mmap --mlock"},
		{"mmap+mlock", legacy, " --mlock"},
		{"none", legacyNoDIO, " --no-mmap"},
		{"mlock", legacyNoDIO, " --no-mmap --mlock"},
		{"mmap+mlock", legacyNoDIO, " --mlock"},
	} {
		line := launch(c.mode, c.facts)
		if !strings.HasSuffix(line, c.want) {
			t.Errorf("%s on %v: %s, want the suffix %q", c.mode, c.facts, line, c.want)
		}
		if strings.Contains(c.want, "--load-mode") && strings.Count(line, "--load-mode") != 1 {
			t.Errorf("%s on %v emitted --load-mode %d times: %s", c.mode, c.facts, strings.Count(line, "--load-mode"), line)
		}
		if !strings.Contains(c.want, "--load-mode") && strings.Contains(line, "--load-mode") {
			t.Errorf("legacy %s on %v must not emit --load-mode: %s", c.mode, c.facts, line)
		}
	}
	// Param metadata declares --load-mode and ParamsForInstall reflects legacy flags.
	var loadParam *v1.Param
	for _, p := range rt.Params() {
		if p.GetName() == "load_mode" {
			loadParam = p
			break
		}
	}
	if loadParam == nil || loadParam.GetFlag() != "--load-mode" {
		t.Fatalf("load_mode param = %v, want Flag --load-mode", loadParam)
	}
	for _, tc := range []struct {
		name  string
		facts map[string]string
		want  string
	}{
		{"modern", modern, "--load-mode"},
		{"legacy with dio", legacy, "--no-mmap / --mlock / --direct-io"},
		{"legacy without dio", legacyNoDIO, "--no-mmap / --mlock"},
	} {
		var foundParam *v1.Param
		for _, p := range ParamsForInstall(rt, recorded(tc.facts)) {
			if p.GetName() == "load_mode" {
				foundParam = p
				break
			}
		}
		if foundParam == nil || foundParam.GetFlag() != tc.want {
			t.Errorf("ParamsForInstall(%s) load_mode flag = %q, want %q", tc.name, foundParam.GetFlag(), tc.want)
		}
		if tc.name == "legacy without dio" && slices.Contains(foundParam.GetChoices(), "dio") {
			t.Errorf("ParamsForInstall(%s) must omit dio from load_mode choices: %v", tc.name, foundParam.GetChoices())
		}
	}
	// Legacy install without --direct-io rejects dio cleanly.
	if p, err := Resolve(rt, map[string]string{"load_mode": "dio"}); err != nil {
		t.Fatal(err)
	} else if _, err := rt.Launch(Launch{Name: "m", Params: p, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, InstallRecord: recorded(legacyNoDIO)}); !errors.Is(err, ErrParam) {
		t.Fatalf("legacyNoDIO + dio err = %v, want ErrParam", err)
	}
	// Unrecognized load_mode passed directly to Launch is rejected cleanly.
	if p, err := Resolve(rt, nil); err != nil {
		t.Fatal(err)
	} else {
		p["load_mode"] = "bogus"
		if _, err := rt.Launch(Launch{Name: "m", Params: p, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, InstallRecord: recorded(legacy)}); !errors.Is(err, ErrParam) {
			t.Fatalf("bogus load_mode err = %v, want ErrParam", err)
		}
	}
	for _, mode := range []string{"auto", "mmap"} {
		if line := launch(mode, legacy); strings.Contains(line, "--no-mmap") || strings.Contains(line, "--mlock") || strings.Contains(line, "--direct-io") {
			t.Errorf("%s is the old default and takes no flag: %s", mode, line)
		}
	}
	params, _ := Resolve(rt, nil)
	in := Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, InstallRecord: recorded(modern)}
	if cmd, err := rt.Launch(in); err != nil || strings.Contains(strings.Join(cmd.Args, " "), "--load-mode") || cmd.Params["load_mode"] != "" {
		t.Fatalf("unset %v %v", cmd, err)
	}
	// The chain head takes the mode through the same command.
	params["load_mode"] = "dio"
	in.InstallRecord = recorded(map[string]string{factRPC: "/bin/rpc-server", factRPCFlag: "--rpc", factLoadMode: "--load-mode", "devices": "CUDA0"})
	in.Descriptor = layered(32)
	in.Devices = []*v1.Device{gpu("GPU-h0", "0")}
	in.Seat = &v1.SeatSpec{FormationId: "f1", Shape: v1.Shape_SHAPE_CHAIN, Role: RoleHead, Count: 2, LayerFrom: 16, LayerTo: 32, Devices: []string{"a/GPU-a0", "GPU-h0"}, DeviceBytes: []uint64{1, 2}, DeviceLayers: []uint32{16, 16}, Peers: []*v1.SeatPeer{{NodeId: "a", Role: RoleStage, Rank: 1, Address: "10.0.0.2:50052", Devices: 1, LayerFrom: 0, LayerTo: 16}}}
	if cmd, err := rt.LaunchSeat(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), " --load-mode dio") {
		t.Fatalf("chain head load mode %v %v", cmd, err)
	}
}

func TestLlamaCppShapesAndProbes(t *testing.T) {
	rt := LlamaCpp{}
	shapes := func(facts map[string]string) string {
		var out []string
		for _, s := range rt.Shapes(recorded(facts)) {
			out = append(out, shapeWord(s))
		}
		return strings.Join(out, ",")
	}
	if shapes(nil) != "solo,replicas" {
		t.Fatalf("bare %s", shapes(nil))
	}
	if got := shapes(map[string]string{factRPC: "/bin/rpc-server", factRPCFlag: "--rpc"}); got != "solo,replicas,chain,draft" {
		t.Fatalf("chain, and a draft stage: %s", got)
	}
	if got := shapes(map[string]string{factRPC: "/bin/rpc-server", factRPCFlag: "--rpc", factDraftDevice: "--spec-draft-device", factDraftModel: "--spec-draft-model", factSlotSave: "--slot-save-path"}); got != "solo,replicas,chain,draft,relay" {
		t.Fatalf("all %s", got)
	}
	if got := shapes(map[string]string{factRPCFlag: "--rpc", factDraftDevice: "--spec-draft-device", factDraftModel: "--spec-draft-model"}); got != "solo,replicas,chain,draft" {
		t.Fatalf("no rpc server, still a head: %s", got)
	}
	var files, bench, benchCaps, help, features Probe
	for _, p := range rt.Probes() {
		switch {
		case p.Key == factRPC:
			files = p
		case p.Key == FactBench:
			bench = p
		case p.Key == FactBenchCaps:
			benchCaps = p
		case p.Key == FactFeatures:
			features = p
		case p.Command == nil && p.Facts != nil:
			help = p
		}
	}
	if files.Files == nil || files.Parse != nil {
		t.Fatal("the rpc server is a file probe")
	}
	if c := files.Files(Install{Path: "/opt/llama/bin/llama-server"}); len(c) != 3 || c[0] != "/opt/llama/bin/rpc-server" || c[1] != "/opt/llama/bin/ggml-rpc-server" {
		t.Fatalf("candidates %v", c)
	}
	if bench.Files == nil || bench.Parse != nil {
		t.Fatal("llama-bench is a file probe")
	}
	if benchCaps.Command == nil || benchCaps.Facts == nil || !slices.Equal(benchCaps.Args, []string{"--help"}) || !slices.Equal(benchCaps.Keys, []string{FactBenchCaps, FactBenchLoadMode}) {
		t.Fatalf("bench capabilities probe %+v", benchCaps)
	}
	bf := benchCaps.Facts("  -m, --model <filename>\n  -lm, --load-mode <auto|none|mmap|dio> (default: auto)\n")
	if bf[FactBenchCaps] == "" || bf[FactBenchLoadMode] != "--load-mode:auto,none,mmap,dio" {
		t.Fatalf("bench capability probe facts = %v", bf)
	}
	if features.Parse == nil || len(features.Args) != 1 || features.Args[0] != "--version" {
		t.Fatalf("features probe %+v", features)
	}
	// Probes()[0] still owns "version", untouched by the feature probe
	if rt.Probes()[0].Key != "version" {
		t.Fatalf("first probe key %q, want version", rt.Probes()[0].Key)
	}
	// One reading of the help records every renamed flag's spelling, --spec-type choices, and chonk capabilities
	if help.Facts == nil || len(help.Keys) != len(llamaFlags)+2 || !slices.Contains(help.Keys, FactSpecTypes) || !slices.Contains(help.Keys, FactChonkCaps) || !slices.Contains(help.Keys, factMoeCache) || help.Args[0] != "--help" {
		t.Fatalf("the help probe reads every flag, spec_types, and chonk_caps at once: %+v", help)
	}
	facts := help.Facts("  -lm, --load-mode MODE   model loading mode\n- dio: use DirectIO if available\n--moe-cache-mib N\n--spec-draft-device DEV\n--draft-max N (removed)\n--spec-draft-n-max N\n--spec-ngram-mod-n-max N\n--rpc SERVERS\n--spec-draft-ngl N\n--spec-type TYPE  speculative decoding (values: none, draft-simple, draft-mtp)")
	for key, want := range map[string]string{
		factLoadMode:    "--load-mode",
		factMoeCache:    "--moe-cache-mib",
		factDraftDevice: "--spec-draft-device",
		factDraftMax:    "--spec-draft-n-max",
		factRPCFlag:     "--rpc",
		factDraftLayers: "--spec-draft-ngl",
		factSlotSave:    "",
		factNoMmap:      "",
		FactSpecTypes:   "none,draft-simple,draft-mtp",
	} {
		if facts[key] != want {
			t.Errorf("%s read as %q, want %q", key, facts[key], want)
		}
	}
	legacy := help.Facts("  -dio, --direct-io   use direct I/O if available\n--draft-max N\n--no-mmap\n--mlock\n--model-draft FNAME")
	for key, want := range map[string]string{factLoadMode: "--direct-io", factDraftMax: "--draft-max", factNoMmap: "--no-mmap", factMlock: "--mlock", factDraftModel: "--model-draft", factDraftMin: "", factMoeCache: "", FactSpecTypes: ""} {
		if legacy[key] != want {
			t.Errorf("legacy %s read as %q, want %q", key, legacy[key], want)
		}
	}
	// A flag is only listed as a word of its own, not as the start of a longer one
	if f := help.Facts("--spec-draft-n-max-extra N\n--moe-cache-mib-max N"); f[factDraftMax] != "" || f[factMoeCache] != "" {
		t.Fatalf("a longer flag is not the flag: %v", f)
	}
}

func TestLlamaCppBenchToolAndCandidates(t *testing.T) {
	wantName := "llama-bench"
	if runtime.GOOS == "windows" {
		wantName += ".exe"
	}
	got := benchCandidates(Install{Path: "/b/abc/out/llama-server", Dir: "/b/abc/out"})
	if len(got) != 1 || got[0] != filepath.FromSlash("/b/abc/out/"+wantName) {
		t.Fatalf("bench candidates %v", got)
	}
	split := benchCandidates(Install{Path: "/b/abc/out/bin/llama-server", Dir: "/b/abc/out"})
	if len(split) != 2 || split[0] != filepath.FromSlash("/b/abc/out/bin/"+wantName) || split[1] != filepath.FromSlash("/b/abc/out/"+wantName) {
		t.Fatalf("split bench candidates %v", split)
	}
	for _, cand := range append(got, split...) {
		if strings.Contains(filepath.ToSlash(cand), "/src/build/bin/") {
			t.Fatalf("bench candidate must not reference build source tree: %s", cand)
		}
	}
	rt := LlamaCpp{}
	if tool := rt.BenchTool(recorded(map[string]string{FactBench: " /x/llama-bench "})); tool != "/x/llama-bench" {
		t.Fatalf("bench tool %q", tool)
	}
	if tool := rt.BenchTool(nil); tool != "" {
		t.Fatalf("nil install bench tool %q", tool)
	}
	if tool := rt.BenchTool(recorded(nil)); tool != "" {
		t.Fatalf("missing fact bench tool %q", tool)
	}
}

func TestLlamaCppSpecTypeParsing(t *testing.T) {
	cases := []struct {
		name string
		help string
		want []string
	}{
		{
			name: "available list with env line",
			help: "  --spec-type TYPE                      speculative decoding type (default: none)\n" +
				"                                        available: none, ngram-simple, ngram-map-k, ngram-map-k4v, ngram-mod, ngram-cache\n" +
				"                                        (env: LLAMA_ARG_SPEC_TYPE)\n" +
				"  --spec-draft-model FNAME              draft model\n",
			want: []string{"none", "ngram-simple", "ngram-map-k", "ngram-map-k4v", "ngram-mod", "ngram-cache"},
		},
		{
			name: "multi-line wrapped values list",
			help: "--spec-type TYPE                        speculative decoding type (default: none)\n" +
				"                                        values: none, draft-simple, draft-eagle3, draft-mtp,\n" +
				"                                        draft-dflash, draft-dspark, ngram-simple, ngram-map-k,\n" +
				"                                        ngram-map-k4v, ngram-mod, ngram-cache\n" +
				"                                        (env: LLAMA_ARG_SPEC_TYPE)\n" +
				"--spec-draft-n-max N                    max tokens\n",
			want: []string{"none", "draft-simple", "draft-eagle3", "draft-mtp", "draft-dflash", "draft-dspark", "ngram-simple", "ngram-map-k", "ngram-map-k4v", "ngram-mod", "ngram-cache"},
		},
		{
			name: "bracketed pipe list",
			help: "--spec-type [none|draft-simple|draft-eagle3|draft-mtp|ngram-mod]\n" +
				"                                        speculative decoding type (default: none)\n",
			want: []string{"none", "draft-simple", "draft-eagle3", "draft-mtp", "ngram-mod"},
		},
		{
			name: "braced comma list",
			help: "--spec-type {none,draft-simple,draft-mtp}   speculative decoding type\n",
			want: []string{"none", "draft-simple", "draft-mtp"},
		},
		{
			name: "parenthesized choices",
			help: "--spec-type TYPE   type of speculative decoding (choices: none, draft-simple, draft-mtp) (default: none)\n",
			want: []string{"none", "draft-simple", "draft-mtp"},
		},
		{
			name: "parenthesized default and values",
			help: "--spec-type TYPE   type of speculative decoding (default: none, values: none, draft-simple, ngram-mod)\n",
			want: []string{"none", "draft-simple", "ngram-mod"},
		},
		{
			name: "one of with trailing default inside parens",
			help: "--spec-type TYPE   type of speculative decoding (one of: none, draft-simple, ngram-mod, default: none)\n",
			want: []string{"none", "draft-simple", "ngram-mod"},
		},
		{
			name: "bullet list",
			help: "--spec-type TYPE                        speculative decoding type (default: none)\n" +
				"- none: disable speculative decoding\n" +
				"- draft-simple: simple draft model\n" +
				"- draft-eagle3: EAGLE-3 drafting\n" +
				"- draft-mtp: multi-token prediction\n" +
				"--spec-draft-model FNAME                draft model\n",
			want: []string{"none", "draft-simple", "draft-eagle3", "draft-mtp"},
		},
		{
			name: "short flag header",
			help: "  -st, --spec-type TYPE   speculative decoding (one of: none, draft-simple, or draft-mtp)\n",
			want: []string{"none", "draft-simple", "draft-mtp"},
		},
		{
			name: "colon followed by wrapped bare list",
			help: "--spec-type TYPE                        speculative decoding type:\n" +
				"                                        none, ngram-simple, ngram-map-k,\n" +
				"                                        ngram-mod, ngram-cache (default: none)\n",
			want: []string{"none", "ngram-simple", "ngram-map-k", "ngram-mod", "ngram-cache"},
		},
		{
			name: "quoted fallback with apostrophe in prose",
			help: "--spec-type TYPE   don't pick an unknown value; choose 'none', 'draft-simple', 'draft-mtp' (default: 'none')\n",
			want: []string{"none", "draft-simple", "draft-mtp"},
		},
		{
			name: "unknown future types preserved",
			help: "--spec-type TYPE   values: none, draft-simple, draft-future, medusa\n",
			want: []string{"none", "draft-simple", "draft-future", "medusa"},
		},
		{
			name: "no choices listed",
			help: "--spec-type TYPE   speculative decoding type (default: none)\n--spec-draft-model FNAME\n",
			want: nil,
		},
		{
			name: "mentioned only in another flag description",
			help: "--spec-draft-model FNAME   used with --spec-type draft-simple or draft-mtp\n--draft-max N\n",
			want: nil,
		},
		{
			name: "longer flag prefix ignored",
			help: "--spec-type-extra TYPE   values: foo, bar\n",
			want: nil,
		},
		{
			name: "absent flag",
			help: "--model FNAME\n--ctx-size N\n",
			want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseSpecTypes(c.help)
			if !slices.Equal(got, c.want) {
				t.Fatalf("parseSpecTypes = %v, want %v", got, c.want)
			}
		})
	}
}

func TestLlamaCppChoices(t *testing.T) {
	var ic InstallChoices = LlamaCpp{}
	if got := ic.Choices(nil); got != nil {
		t.Fatalf("nil install choices = %v", got)
	}
	if got := ic.Choices(recorded(nil)); got != nil {
		t.Fatalf("empty facts choices = %v", got)
	}
	if got := ic.Choices(recorded(map[string]string{FactSpecTypes: " , "})); got != nil {
		t.Fatalf("blank spec_types choices = %v", got)
	}
	got := ic.Choices(recorded(map[string]string{FactSpecTypes: "none, draft-simple, draft-mtp"}))
	if want := []string{"none", "draft-simple", "draft-mtp"}; !slices.Equal(got["spec_type"], want) || len(got) != 1 {
		t.Fatalf("choices = %v, want spec_type=%v", got, want)
	}
}

func TestLlamaCppFeatureParsing(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
		ok   bool
	}{
		{
			name: "plain version emits no features",
			out:  "version: 6100 (abc123)\nbuilt with cc (GCC) 13.3.0 for x86_64-linux-gnu\n",
			want: "",
			ok:   false,
		},
		{
			name: "x86 system_info and cuda init",
			out: "ggml_cuda_init: found 1 CUDA devices:\n" +
				"  Device 0: NVIDIA GeForce RTX 4090, compute capability 8.9, VMM: yes\n" +
				"version: 6100 (abc123)\n" +
				"built with GNU 13.3.0 for Linux x86_64\n" +
				"system_info: n_threads = 16 (n_threads_batch = 16) / 32 | CPU : SSE3 = 1 | SSSE3 = 1 | AVX = 1 | AVX_VNNI = 0 | AVX2 = 1 | F16C = 1 | FMA = 1 | BMI2 = 1 | AVX512 = 1 | LLAMAFILE = 1 | OPENMP = 1 | REPACK = 1 | CUDA : ARCHS = 890 | USE_GRAPHS = 1 |\n",
			want: "AVX,AVX2,AVX512,BMI2,CUDA,F16C,FMA,LLAMAFILE,OPENMP,REPACK,SSE3,SSSE3",
			ok:   true,
		},
		{
			name: "apple metal system_info",
			out: "ggml_metal_device_init: GPU name: Apple M4 Max\n" +
				"version: 6200 (def456)\n" +
				"system_info: n_threads = 12 / 16 | CPU : NEON = 1 | ARM_FMA = 1 | FP16_VA = 1 | DOTPROD = 1 | ACCELERATE = 1 | REPACK = 1 | Metal : EMBED_LIBRARY = 1 |\n",
			want: "ACCELERATE,ARM_FMA,DOTPROD,FP16_VA,METAL,NEON,REPACK",
			ok:   true,
		},
		{
			name: "dynamic backend loader vulkan and hip",
			out: "load_backend: loaded RPC backend from /opt/llama/libggml-rpc.so\n" +
				"load_backend: loaded Vulkan backend from /opt/llama/libggml-vulkan.so\n" +
				"load_backend: loaded HIP backend from /opt/llama/libggml-hip.so\n" +
				"load_backend: loaded CPU backend from /opt/llama/libggml-cpu.so\n" +
				"version: 6200 (def456)\n",
			want: "ROCM,VULKAN",
			ok:   true,
		},
		{
			name: "hipified ggml_cuda_init reports ROCM not CUDA",
			out:  "ggml_cuda_init: found 1 ROCm devices:\n  Device 0: AMD Radeon RX 7900 XTX\nversion: 6200\n",
			want: "ROCM",
			ok:   true,
		},
		{
			name: "device listing lines",
			out:  "Available devices:\n  CUDA0: RTX 4090 (24000 MiB)\n  Vulkan0: RADV (16000 MiB)\n  MTL0: Apple M4\n",
			want: "CUDA,METAL,VULKAN",
			ok:   true,
		},
		{
			name: "explicit features line",
			out:  "version: 6200\nfeatures: AVX2, AVX512, FMA, F16C, BMI2, OPENMP, REPACK, CUDA, LLAMAFILE\n",
			want: "AVX2,AVX512,BMI2,CUDA,F16C,FMA,LLAMAFILE,OPENMP,REPACK",
			ok:   true,
		},
		{
			name: "falsy flags excluded",
			out:  "AVX512 = 0 | CUDA: 0\n  CUDA: off\n",
			want: "",
			ok:   false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseFeatures(c.out)
			if ok != c.ok || got != c.want {
				t.Fatalf("parseFeatures = (%q, %v), want (%q, %v)", got, ok, c.want, c.ok)
			}
		})
	}
}
