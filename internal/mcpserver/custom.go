package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listCustomRuntimesIn struct {
	Query string `json:"query,omitempty" jsonschema:"filter by runtime id, name, description, or path"`
}

type getCustomRuntimeIn struct {
	ID string `json:"id" jsonschema:"custom runtime id"`
}

type putCustomRuntimeIn struct {
	ID      string `json:"id,omitempty" jsonschema:"custom runtime id; overrides id inside raw_yaml when set"`
	RawYAML string `json:"raw_yaml" jsonschema:"declarative CustomRuntimeSpec YAML document (written verbatim to <custom_dir>/<id>/runtime.yaml)"`
}

type deleteCustomRuntimeIn struct {
	ID    string `json:"id" jsonschema:"custom runtime id to delete"`
	Force bool   `json:"force,omitempty" jsonschema:"delete even if referenced by a slot or running instance"`
}

type previewCustomRuntimeIn struct {
	RawYAML  string            `json:"raw_yaml" jsonschema:"declarative CustomRuntimeSpec YAML document to validate and dry-run render"`
	SlotName string            `json:"slot_name,omitempty" jsonschema:"sample slot or route name for template rendering"`
	Params   map[string]string `json:"params,omitempty" jsonschema:"sample launch parameter overrides"`
	Args     string            `json:"args,omitempty" jsonschema:"sample extra command arguments"`
}

type listRuntimeFilesIn struct {
	RuntimeID string `json:"runtime_id" jsonschema:"custom runtime id"`
	Prefix    string `json:"prefix,omitempty" jsonschema:"optional relative path prefix filter"`
}

type readRuntimeFileIn struct {
	RuntimeID string `json:"runtime_id" jsonschema:"custom runtime id"`
	Path      string `json:"path" jsonschema:"relative path inside the custom runtime bundle directory"`
	MaxBytes  uint64 `json:"max_bytes,omitempty" jsonschema:"maximum bytes to read (default 1 MiB)"`
}

type putRuntimeFileIn struct {
	RuntimeID     string `json:"runtime_id" jsonschema:"custom runtime id"`
	Path          string `json:"path" jsonschema:"relative path inside the custom runtime bundle directory (e.g. server.py, start.sh, config.toml)"`
	Content       string `json:"content,omitempty" jsonschema:"UTF-8 text content to write"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"base64-encoded binary content to write (takes precedence over content when set)"`
	Executable    bool   `json:"executable,omitempty" jsonschema:"set executable mode bits (0755) on the written file"`
}

type deleteRuntimeFileIn struct {
	RuntimeID string `json:"runtime_id" jsonschema:"custom runtime id"`
	Path      string `json:"path" jsonschema:"relative file or directory path to delete from the bundle directory"`
}

type listSlotFilesIn struct {
	SlotID string `json:"slot_id" jsonschema:"slot id, slot name, or standalone instance name"`
	Prefix string `json:"prefix,omitempty" jsonschema:"optional relative path prefix filter"`
}

type readSlotFileIn struct {
	SlotID   string `json:"slot_id" jsonschema:"slot id, slot name, or standalone instance name"`
	Path     string `json:"path" jsonschema:"relative path inside the persistent slot state directory"`
	MaxBytes uint64 `json:"max_bytes,omitempty" jsonschema:"maximum bytes to read (default 1 MiB)"`
}

type putSlotFileIn struct {
	SlotID        string `json:"slot_id" jsonschema:"slot id, slot name, or standalone instance name"`
	Path          string `json:"path" jsonschema:"relative path inside the persistent slot state directory (e.g. config.yaml, settings.json, data/state.db)"`
	Content       string `json:"content,omitempty" jsonschema:"UTF-8 text content to write"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"base64-encoded binary content to write (takes precedence over content when set)"`
	Executable    bool   `json:"executable,omitempty" jsonschema:"set executable mode bits (0755) on the written file"`
}

type deleteSlotFileIn struct {
	SlotID string `json:"slot_id" jsonschema:"slot id, slot name, or standalone instance name"`
	Path   string `json:"path" jsonschema:"relative file or directory path to delete from the slot workspace"`
}

type instanceStdinIn struct {
	ID         string `json:"id" jsonschema:"running instance id or name"`
	Input      string `json:"input" jsonschema:"text written to the process stdin (include trailing newline for console commands)"`
	WaitMs     uint32 `json:"wait_ms,omitempty" jsonschema:"milliseconds to wait for subsequent output lines (0 returns immediately, max 30000)"`
	UntilRegex string `json:"until_regex,omitempty" jsonschema:"optional regex; stop waiting early once a new log line matches"`
}

type invokeRouteIn struct {
	Route            string            `json:"route" jsonschema:"route name or custom instance id/name"`
	Port             string            `json:"port,omitempty" jsonschema:"optional named port on multi-port custom runtimes"`
	Method           string            `json:"method,omitempty" jsonschema:"HTTP method (default POST)"`
	Path             string            `json:"path,omitempty" jsonschema:"request path on the upstream (default /)"`
	Query            string            `json:"query,omitempty" jsonschema:"optional URL query string without leading ?"`
	Headers          map[string]string `json:"headers,omitempty" jsonschema:"optional HTTP request headers"`
	Body             string            `json:"body,omitempty" jsonschema:"UTF-8 request body (JSON, text, etc.)"`
	BodyBase64       string            `json:"body_base64,omitempty" jsonschema:"base64-encoded binary request body (takes precedence over body when set)"`
	TimeoutSeconds   uint32            `json:"timeout_seconds,omitempty" jsonschema:"request timeout in seconds (default 60)"`
	MaxResponseBytes uint64            `json:"max_response_bytes,omitempty" jsonschema:"maximum response bytes returned (default 16 MiB)"`
}

func decodeFilePayload(textContent, b64Content string) ([]byte, error) {
	if b64Content != "" {
		return base64.StdEncoding.DecodeString(b64Content)
	}
	return []byte(textContent), nil
}

func formatReadFileResult(path string, data []byte, total uint64, truncated, executable bool) *mcp.CallToolResult {
	out := map[string]any{
		"path":        path,
		"total_bytes": total,
		"truncated":   truncated,
		"executable":  executable,
	}
	if utf8.Valid(data) {
		out["content"] = string(data)
	} else {
		out["content_base64"] = base64.StdEncoding.EncodeToString(data)
		out["binary"] = true
	}
	raw, _ := json.Marshal(out)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}
}

func (n *nebu) addCustomTools(s *mcp.Server, ro *mcp.ToolAnnotations) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_custom_runtimes",
		Description: "Lists all declarative black-box custom runtimes discovered from the drop-in custom directory and watched folders, with their validity conditions, spec paths, and bundle directories.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listCustomRuntimesIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.ListCustomRuntimes(ctx, connect.NewRequest(&v1.ListCustomRuntimesRequest{Query: in.Query}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_custom_runtime",
		Description: "Returns one custom runtime definition with its raw YAML, parsed spec, validation status, bundle directory, and bundle file listing.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getCustomRuntimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.GetCustomRuntime(ctx, connect.NewRequest(&v1.GetCustomRuntimeRequest{Id: in.ID}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "put_custom_runtime",
		Description: "Creates or updates a declarative black-box custom runtime by writing runtime.yaml into the watched custom directory and immediately registering it for launch.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in putCustomRuntimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.PutCustomRuntime(ctx, connect.NewRequest(&v1.PutCustomRuntimeRequest{Id: in.ID, RawYaml: in.RawYAML}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_custom_runtime",
		Description: "Deletes a writable custom runtime and its bundle directory. Pass force=true to remove even if referenced by a slot or running instance.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in deleteCustomRuntimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.DeleteCustomRuntime(ctx, connect.NewRequest(&v1.DeleteCustomRuntimeRequest{Id: in.ID, Force: in.Force}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "preview_custom_runtime",
		Description: "Validates a custom runtime YAML spec and renders a dry-run preview of its command, args, environment variables, allocated ports, and warnings without saving or launching.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in previewCustomRuntimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.PreviewCustomRuntime(ctx, connect.NewRequest(&v1.PreviewCustomRuntimeRequest{
			RawYaml:  in.RawYAML,
			SlotName: in.SlotName,
			Params:   in.Params,
			Args:     in.Args,
		}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_runtime_files",
		Description: "Lists files inside a custom runtime's bundle directory (scripts, binaries, configs, runtime.yaml).",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listRuntimeFilesIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.ListRuntimeFiles(ctx, connect.NewRequest(&v1.ListRuntimeFilesRequest{RuntimeId: in.RuntimeID, Prefix: in.Prefix}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "read_runtime_file",
		Description: "Reads a file from a custom runtime's bundle directory (UTF-8 text directly, or base64 for binary files).",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in readRuntimeFileIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.ReadRuntimeFile(ctx, connect.NewRequest(&v1.ReadRuntimeFileRequest{RuntimeId: in.RuntimeID, Path: in.Path, MaxBytes: in.MaxBytes}))
		if err != nil {
			return nil, nil, unwrap(err)
		}
		return formatReadFileResult(r.Msg.GetPath(), r.Msg.GetContent(), r.Msg.GetTotalBytes(), r.Msg.GetTruncated(), r.Msg.GetExecutable()), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "put_runtime_file",
		Description: "Creates or overwrites a file inside a writable custom runtime's bundle directory (such as wrapper scripts, servers, jars, or configs).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in putRuntimeFileIn) (*mcp.CallToolResult, any, error) {
		data, err := decodeFilePayload(in.Content, in.ContentBase64)
		if err != nil {
			return nil, nil, fmt.Errorf("decode content: %w", err)
		}
		r, err := n.custom.PutRuntimeFile(ctx, connect.NewRequest(&v1.PutRuntimeFileRequest{
			RuntimeId:  in.RuntimeID,
			Path:       in.Path,
			Content:    data,
			Executable: in.Executable,
		}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_runtime_file",
		Description: "Deletes a file or subdirectory from a writable custom runtime's bundle directory.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in deleteRuntimeFileIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.DeleteRuntimeFile(ctx, connect.NewRequest(&v1.DeleteRuntimeFileRequest{RuntimeId: in.RuntimeID, Path: in.Path}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_slot_files",
		Description: "Lists files inside a slot's (or standalone instance's) persistent state workspace directory.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listSlotFilesIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.ListSlotFiles(ctx, connect.NewRequest(&v1.ListSlotFilesRequest{SlotId: in.SlotID, Prefix: in.Prefix}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "read_slot_file",
		Description: "Reads a file from a slot's persistent state workspace directory.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in readSlotFileIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.ReadSlotFile(ctx, connect.NewRequest(&v1.ReadSlotFileRequest{SlotId: in.SlotID, Path: in.Path, MaxBytes: in.MaxBytes}))
		if err != nil {
			return nil, nil, unwrap(err)
		}
		return formatReadFileResult(r.Msg.GetPath(), r.Msg.GetContent(), r.Msg.GetTotalBytes(), r.Msg.GetTruncated(), r.Msg.GetExecutable()), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "put_slot_file",
		Description: "Writes a file into a slot's persistent state workspace directory (such as config files, workflow JSON, or persistent runtime state).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in putSlotFileIn) (*mcp.CallToolResult, any, error) {
		data, err := decodeFilePayload(in.Content, in.ContentBase64)
		if err != nil {
			return nil, nil, fmt.Errorf("decode content: %w", err)
		}
		r, err := n.custom.PutSlotFile(ctx, connect.NewRequest(&v1.PutSlotFileRequest{
			SlotId:     in.SlotID,
			Path:       in.Path,
			Content:    data,
			Executable: in.Executable,
		}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_slot_file",
		Description: "Deletes a file or subdirectory from a slot's persistent state workspace directory.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in deleteSlotFileIn) (*mcp.CallToolResult, any, error) {
		r, err := n.custom.DeleteSlotFile(ctx, connect.NewRequest(&v1.DeleteSlotFileRequest{SlotId: in.SlotID, Path: in.Path}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "instance_stdin",
		Description: "Writes text to a running instance's stdin when stdin is enabled, optionally waiting for matching output lines (for interactive consoles such as game servers, REPLs, or CLI daemons).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in instanceStdinIn) (*mcp.CallToolResult, any, error) {
		r, err := n.instance.SendStdin(ctx, connect.NewRequest(&v1.SendStdinRequest{
			Id:         in.ID,
			Input:      in.Input,
			WaitMs:     in.WaitMs,
			UntilRegex: in.UntilRegex,
		}))
		return n.as(true)(msgOf(r, err))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "invoke_route",
		Description: "Invokes any HTTP endpoint on a custom runtime route or standard gateway route with arbitrary method, path, query, headers, and body, returning status, headers, and MIME-aware response content.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in invokeRouteIn) (*mcp.CallToolResult, any, error) {
		body, err := decodeFilePayload(in.Body, in.BodyBase64)
		if err != nil {
			return nil, nil, fmt.Errorf("decode body: %w", err)
		}
		r, err := n.custom.InvokeRoute(ctx, connect.NewRequest(&v1.InvokeRouteRequest{
			Route:            in.Route,
			Port:             in.Port,
			Method:           in.Method,
			Path:             in.Path,
			Query:            in.Query,
			Headers:          in.Headers,
			Body:             body,
			TimeoutSeconds:   in.TimeoutSeconds,
			MaxResponseBytes: in.MaxResponseBytes,
		}))
		if err != nil {
			return nil, nil, unwrap(err)
		}
		resp := r.Msg
		ct := strings.ToLower(strings.TrimSpace(resp.GetContentType()))
		data := resp.GetBody()
		meta := map[string]any{
			"status":       resp.GetStatus(),
			"content_type": resp.GetContentType(),
			"headers":      resp.GetHeaders(),
			"total_bytes":  resp.GetTotalBytes(),
			"truncated":    resp.GetTruncated(),
			"duration_ms":  resp.GetDurationMs(),
		}
		if strings.HasPrefix(ct, "image/") && len(data) > 0 {
			metaJSON, _ := json.Marshal(meta)
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: string(metaJSON)},
					&mcp.ImageContent{MIMEType: http.DetectContentType(data), Data: data},
				},
			}, nil, nil
		}
		if utf8.Valid(data) {
			meta["body"] = string(data)
		} else {
			meta["body_base64"] = base64.StdEncoding.EncodeToString(data)
			meta["binary"] = true
		}
		raw, _ := json.Marshal(meta)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
	})
}
