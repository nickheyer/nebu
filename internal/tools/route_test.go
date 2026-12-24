package tools

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestDiscoverCustomInterfaceOpenAPIAndDeclarativeAndDynamicRegistry(t *testing.T) {
	ctx := context.Background()

	// Mock custom server exposing OpenAPI 3.x + binary GLB response + declarative HTTP endpoint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/openapi.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"openapi": "3.0.0",
				"paths": {
					"/mesh/{id}": {
						"get": {
							"operationId": "getMesh",
							"summary": "Download 3D mesh",
							"parameters": [{"name":"id","in":"path","required":true,"schema":{"type":"string"}}]
						}
					}
				}
			}`)
		case "/mesh/cube":
			w.Header().Set("Content-Type", "model/gltf-binary")
			_, _ = w.Write([]byte("glTF-binary-payload"))
		case "/score":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"echo":` + string(body) + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	_, pStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(pStr)

	var stdinSent string
	spec := &v1.CustomRuntimeSpec{
		Id: "mesh-gen",
		Ports: []*v1.CustomPort{
			{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Interface: &v1.CustomInterface{
			OpenapiPath: "/openapi.json",
			Operations: []*v1.CustomOperation{
				{
					Name:        "score",
					Description: "Score payload",
					Method:      "POST",
					Path:        "/score",
					InputSchema: `{"type":"object","properties":{"x":{"type":"number"}}}`,
				},
				{
					Name:          "say",
					Description:   "Broadcast on stdin",
					StdinTemplate: "say {{.msg}}",
					InputSchema:   `{"type":"object","properties":{"msg":{"type":"string"}}}`,
				},
				{
					Name:        "ping",
					Description: "Exec helper",
					Exec:        []string{"/bin/sh", "-c", "echo pong-{{.who}}"},
					ReadOnly:    true,
					InputSchema: `{"type":"object","properties":{"who":{"type":"string"}}}`,
				},
			},
		},
	}

	rs, ops, err := DiscoverCustomInterface(ctx, RouteDiscoveryOptions{
		RouteName:  "mesh",
		InstanceID: "inst-1",
		Spec:       spec,
		Ports:      map[string]int{"api": port},
		StateDir:   t.TempDir(),
		SendStdin: func(_ context.Context, _ string, input string, _ uint32, _ string) ([]string, bool, error) {
			stdinSent = input
			return []string{"[Server] " + strings.TrimSpace(input)}, true, nil
		},
	})
	if err != nil {
		t.Fatalf("DiscoverCustomInterface: %v", err)
	}
	if rs == nil || len(ops) != 4 {
		t.Fatalf("expected RouteServer with 4 ops, got rs=%v ops=%+v", rs, ops)
	}

	reg := New(nil, events.New())
	reg.RegisterDynamic(rs.Name(), rs)
	// Applying settings tool servers must NOT remove live dynamic route servers.
	reg.Apply(ctx, nil)
	if !reg.Known("route:mesh") {
		t.Fatal("RegisterDynamic server lost after Apply")
	}

	// 1. Call OpenAPI-discovered binary tool -> returns generic resource ToolPart!
	res, err := reg.Call(ctx, "", "route_mesh__getMesh", json.RawMessage(`{"id":"cube"}`))
	if err != nil || res.Failed {
		t.Fatalf("getMesh failed: %+v err=%v", res, err)
	}
	if len(res.Parts) != 1 || res.Parts[0].Type != "resource" || res.Parts[0].MediaType != "model/gltf-binary" || res.Parts[0].SizeBytes == 0 {
		t.Fatalf("expected binary resource part, got %+v", res.Parts)
	}

	// 2. Call declarative HTTP JSON op.
	res2, err := reg.Call(ctx, "", "route_mesh__score", json.RawMessage(`{"x":42}`))
	if err != nil || !strings.Contains(res2.Text(), "42") {
		t.Fatalf("score = %+v err=%v", res2, err)
	}

	// 3. Call declarative stdin op (like Minecraft say!).
	res3, err := reg.Call(ctx, "", "route_mesh__say", json.RawMessage(`{"msg":"hello world"}`))
	if err != nil || stdinSent != "say hello world\n" || !strings.Contains(res3.Text(), "say hello world") {
		t.Fatalf("say: stdinSent=%q res=%+v err=%v", stdinSent, res3, err)
	}

	// 4. Call declarative exec op.
	res4, err := reg.Call(ctx, "", "route_mesh__ping", json.RawMessage(`{"who":"nebu"}`))
	if err != nil || strings.TrimSpace(res4.Text()) != "pong-nebu" {
		t.Fatalf("ping = %+v err=%v", res4, err)
	}

	reg.UnregisterDynamic("route:mesh")
	if reg.Known("route:mesh") {
		t.Fatal("UnregisterDynamic did not remove route:mesh")
	}
}
