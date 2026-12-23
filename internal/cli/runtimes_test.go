package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

type fakeInspectRuntimeService struct {
	nebuv1connect.UnimplementedRuntimeServiceHandler
	installs []*v1.Install
	lastReq  *v1.InspectInstallRequest
	resp     *v1.InspectInstallResponse
}

func (f *fakeInspectRuntimeService) ListInstalls(_ context.Context, _ *connect.Request[v1.ListInstallsRequest]) (*connect.Response[v1.ListInstallsResponse], error) {
	return connect.NewResponse(&v1.ListInstallsResponse{Installs: f.installs}), nil
}

func (f *fakeInspectRuntimeService) InspectInstall(_ context.Context, req *connect.Request[v1.InspectInstallRequest]) (*connect.Response[v1.InspectInstallResponse], error) {
	f.lastReq = req.Msg
	return connect.NewResponse(f.resp), nil
}

func TestRuntimesInstallsAndInspectCLI(t *testing.T) {
	caps := runtimes.ParseBenchHelp("  -m, --model <f>\n  -lm, --load-mode <auto|none|mmap|dio> (default: auto)\n")
	svc := &fakeInspectRuntimeService{
		installs: []*v1.Install{{
			Id:        "in-llama-1",
			RuntimeId: "llamacpp",
			Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
			Version:   "b7000",
			Path:      "/opt/llama/out/llama-server",
			Facts: map[string]string{
				"commit":                   "abcdef12",
				runtimes.FactBench:         "/opt/llama/out/llama-bench",
				runtimes.FactBenchLoadMode: caps.LoadModeSummary(),
				runtimes.FactBenchCaps:     runtimes.EncodeBenchCapabilities(caps),
			},
		}},
		resp: &v1.InspectInstallResponse{
			InstallId:  "in-llama-1",
			RuntimeId:  "llamacpp",
			Target:     "bench",
			Query:      "capabilities",
			Binary:     "/opt/llama/out/llama-bench",
			ExitCode:   0,
			Stdout:     `{"load_mode_flag":"--load-mode"}`,
			DurationMs: 12,
			Facts: map[string]string{
				runtimes.FactBench:         "/opt/llama/out/llama-bench",
				runtimes.FactBenchLoadMode: caps.LoadModeSummary(),
				runtimes.FactBenchCaps:     runtimes.EncodeBenchCapabilities(caps),
			},
			AvailableTargets: []*v1.DiagnosticTargetInfo{
				{
					Name:      "server",
					Available: true,
					Binary:    "/opt/llama/out/llama-server",
					Queries:   []*v1.DiagnosticQueryInfo{{Name: "capabilities"}, {Name: "help"}, {Name: "version"}, {Name: "list_devices"}},
				},
				{
					Name:      "bench",
					Available: true,
					Binary:    "/opt/llama/out/llama-bench",
					Queries:   []*v1.DiagnosticQueryInfo{{Name: "capabilities"}, {Name: "help"}, {Name: "version"}, {Name: "list_devices"}},
				},
			},
		},
	}

	mux := http.NewServeMux()
	mux.Handle(nebuv1connect.NewRuntimeServiceHandler(svc))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// nebu runtimes installs shows bench_load_mode in CAPABILITIES and keeps raw bench_capabilities JSON out of FACTS.
	out, errOut, code := runCLI(t, t.TempDir(), "", srv.URL, "runtimes", "installs")
	if code != 0 {
		t.Fatalf("runtimes installs exited %d: %s", code, errOut)
	}
	contains(t, out, "bench=llama-bench", "bench_load_mode=--load-mode:auto,none,mmap,dio", "commit=abcdef12")
	if strings.Contains(out, "bench_capabilities=") {
		t.Fatalf("runtimes installs leaked raw bench_capabilities JSON in FACTS: %s", out)
	}

	// nebu runtimes inspect with positional install-id, --target, and --query.
	out, errOut, code = runCLI(t, t.TempDir(), "", srv.URL, "runtimes", "inspect", "in-llama-1", "--target", "bench", "--query", "capabilities")
	if code != 0 {
		t.Fatalf("runtimes inspect exited %d: %s", code, errOut)
	}
	if svc.lastReq.GetInstallId() != "in-llama-1" || svc.lastReq.GetTarget() != "bench" || svc.lastReq.GetQuery() != "capabilities" {
		t.Fatalf("InspectInstall request = %+v", svc.lastReq)
	}
	contains(t, out, "in-llama-1", "bench", "TARGETS", "/opt/llama/out/llama-bench", "2 flags", "STDOUT")

	// nebu --json runtimes inspect --runtime llamacpp --query help returns structured JSON.
	svc.resp.Query = "help"
	svc.resp.Stdout = "usage: llama-server [options]"
	svc.resp.Stderr = "note: stderr"
	out, errOut, code = runCLI(t, t.TempDir(), "", srv.URL, "--json", "runtimes", "inspect", "--runtime", "llamacpp", "--query", "help")
	if code != 0 {
		t.Fatalf("runtimes inspect --json exited %d: %s", code, errOut)
	}
	if svc.lastReq.GetInstallId() != "" || svc.lastReq.GetRuntimeId() != "llamacpp" || svc.lastReq.GetQuery() != "help" {
		t.Fatalf("InspectInstall json request = %+v", svc.lastReq)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, out)
	}
	if decoded["stdout"] != "usage: llama-server [options]" || decoded["stderr"] != "note: stderr" {
		t.Fatalf("decoded json = %v", decoded)
	}

	// Missing both install-id and --runtime returns usage error.
	_, errOut, code = runCLI(t, t.TempDir(), "", srv.URL, "runtimes", "inspect")
	if code == 0 || !strings.Contains(errOut, "usage: nebu runtimes inspect") {
		t.Fatalf("missing target/runtime should fail with usage, got code=%d err=%q", code, errOut)
	}
}
