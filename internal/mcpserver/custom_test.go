package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCustomRuntimeMCPToolsFlow(t *testing.T) {
	ctx := context.Background()
	reg, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	cm := &custom.Manager{
		Dir:      t.TempDir(),
		StateDir: t.TempDir(),
		Runtimes: reg,
		Events:   bus,
	}
	if err := cm.Load(ctx); err != nil {
		t.Fatal(err)
	}

	srv := New(Deps{
		Runtimes: reg,
		Custom:   cm,
		Events:   bus,
	})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-morpheus", Version: "1.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// 1. Preview a custom runtime YAML via MCP.
	yamlSpec := `
id: mc-test
name: Minecraft Test
launch:
  command: /bin/sh
  args: ["{{.BundleDir}}/start.sh"]
  workdir: "{{.StateDir}}"
  stdin: true
  model: none
ports:
  - name: game
    protocol: tcp
    bind: host
    port: 25565
expose:
  - port: game
    listen: "0.0.0.0:25565"
    auth: none
lifecycle:
  ready:
    log_match: "Done"
  stop:
    stdin: "stop\n"
`
	prev := call(t, cs, "preview_custom_runtime", map[string]any{"raw_yaml": yamlSpec, "slot_name": "survival"}, "")
	if valid, _ := prev["valid"].(bool); !valid {
		t.Fatalf("preview not valid: %+v", prev)
	}

	// 2. Create the custom runtime via MCP.
	put := call(t, cs, "put_custom_runtime", map[string]any{"raw_yaml": yamlSpec}, "")
	rtObj, _ := put["runtime"].(map[string]any)
	if rtObj["id"] != "mc-test" || rtObj["valid"] != true {
		t.Fatalf("put_custom_runtime = %+v", put)
	}

	// 3. Write bundle file and slot workspace file via MCP.
	call(t, cs, "put_runtime_file", map[string]any{
		"runtime_id": "mc-test",
		"path":       "start.sh",
		"content":    "#!/bin/sh\necho Done\n",
		"executable": true,
	}, "")
	readBundle := call(t, cs, "read_runtime_file", map[string]any{
		"runtime_id": "mc-test",
		"path":       "start.sh",
	}, "")
	if !strings.Contains(readBundle["content"].(string), "echo Done") || readBundle["executable"] != true {
		t.Fatalf("read_runtime_file = %+v", readBundle)
	}

	call(t, cs, "put_slot_file", map[string]any{
		"slot_id": "survival",
		"path":    "eula.txt",
		"content": "eula=true\n",
	}, "")
	readSlot := call(t, cs, "read_slot_file", map[string]any{
		"slot_id": "survival",
		"path":    "eula.txt",
	}, "")
	if readSlot["content"] != "eula=true\n" {
		t.Fatalf("read_slot_file = %+v", readSlot)
	}

	// 4. List & delete via MCP.
	listed := call(t, cs, "list_custom_runtimes", map[string]any{}, "")
	if items, _ := listed["runtimes"].([]any); len(items) != 1 {
		t.Fatalf("list_custom_runtimes = %+v", listed)
	}
	call(t, cs, "delete_custom_runtime", map[string]any{"id": "mc-test"}, "")
	listed2 := call(t, cs, "list_custom_runtimes", map[string]any{}, "")
	if items, _ := listed2["runtimes"].([]any); len(items) != 0 {
		t.Fatalf("expected 0 runtimes after delete, got %+v", listed2)
	}
}
