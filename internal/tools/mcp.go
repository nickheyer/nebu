package tools

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// Waits between connection attempts, doubling to the longest
	reconnectMin   = 2 * time.Second
	reconnectMax   = time.Minute
	connectTimeout = 30 * time.Second
	// Bytes of a stdio server's stderr kept for its error message
	stderrKeep = 4096
)

var toolNameChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// A tool server speaking MCP, over a command's streams or an HTTP endpoint
type mcpServer struct {
	spec    *v1.ToolServer
	log     *slog.Logger
	mu      sync.Mutex
	session *mcp.ClientSession
	tools   []Tool
	// All tools discovered on the server before allowed_tools filtering
	catalog []Tool
	// The last lines the command wrote to stderr, for the error when it dies
	stderr *tailWriter
}

func newMCP(spec *v1.ToolServer, log *slog.Logger) *mcpServer {
	return &mcpServer{spec: spec, log: log}
}

func (m *mcpServer) Name() string            { return m.spec.GetName() }
func (m *mcpServer) Kind() v1.ToolServerKind { return m.spec.GetKind() }

func (m *mcpServer) Tools() []Tool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Tool(nil), m.tools...)
}

func (m *mcpServer) Catalog() []Tool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Tool(nil), m.catalog...)
}

// Keeps the server connected until ctx ends, reporting each attempt's outcome
func (m *mcpServer) run(ctx context.Context, settle func(error)) {
	wait := reconnectMin
	for ctx.Err() == nil {
		session, err := m.connect(ctx)
		if err != nil {
			settle(err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			wait = min(wait*2, reconnectMax)
			continue
		}
		wait = reconnectMin
		if err := m.refresh(ctx, session); err != nil {
			session.Close()
			settle(err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		m.mu.Lock()
		m.session = session
		m.mu.Unlock()
		settle(nil)
		err = session.Wait()
		m.mu.Lock()
		if m.session == session {
			m.session = nil
		}
		m.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("the server closed the connection")
		}
		settle(m.describe(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Opens one session, a command's or an endpoint's
func (m *mcpServer) connect(ctx context.Context) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "nebu", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(ctx context.Context, req *mcp.ToolListChangedRequest) {
			if err := m.refresh(ctx, req.Session); err != nil {
				m.log.Warn("tool server tools could not be listed again", "server", m.spec.GetName(), "err", err)
			}
		},
	})
	dial, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	var transport mcp.Transport
	switch m.spec.GetKind() {
	case v1.ToolServerKind_TOOL_SERVER_KIND_STDIO:
		cmd := exec.CommandContext(ctx, m.spec.GetCommand(), m.spec.GetArgs()...)
		cmd.Env = proc.Environ()
		for k, v := range m.spec.GetEnv() {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		m.stderr = &tailWriter{}
		cmd.Stderr = m.stderr
		transport = &mcp.CommandTransport{Command: cmd}
	case v1.ToolServerKind_TOOL_SERVER_KIND_HTTP:
		hc := &http.Client{Transport: &headerTransport{headers: m.spec.GetHeaders(), next: http.DefaultTransport}}
		transport = &mcp.StreamableClientTransport{Endpoint: m.spec.GetUrl(), HTTPClient: hc}
		session, err := client.Connect(dial, transport, nil)
		if err == nil {
			return session, nil
		}
		if shouldFallbackSSE(err) {
			sseClient := mcp.NewClient(&mcp.Implementation{Name: "nebu", Version: "1"}, &mcp.ClientOptions{
				ToolListChangedHandler: func(ctx context.Context, req *mcp.ToolListChangedRequest) {
					if rerr := m.refresh(ctx, req.Session); rerr != nil {
						m.log.Warn("tool server tools could not be listed again", "server", m.spec.GetName(), "err", rerr)
					}
				},
			})
			if sseSession, sseErr := sseClient.Connect(dial, &mcp.SSEClientTransport{Endpoint: m.spec.GetUrl(), HTTPClient: hc}, nil); sseErr == nil {
				return sseSession, nil
			}
		}
		return nil, m.describe(err)
	default:
		return nil, fmt.Errorf("tool server %s is neither a command nor an endpoint", m.spec.GetName())
	}
	session, err := client.Connect(dial, transport, nil)
	if err != nil {
		return nil, m.describe(err)
	}
	return session, nil
}

// Whether a Streamable HTTP connect failure suggests a legacy SSE-only MCP endpoint
func shouldFallbackSSE(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "405") ||
		strings.Contains(s, "method not allowed") ||
		strings.Contains(s, "404") ||
		strings.Contains(s, "406") ||
		strings.Contains(s, "not acceptable") ||
		strings.Contains(s, "text/event-stream")
}

// The error with what the command said on stderr, when it said anything
func (m *mcpServer) describe(err error) error {
	if m.stderr == nil {
		return err
	}
	if said := m.stderr.String(); said != "" {
		return fmt.Errorf("%w: %s", err, said)
	}
	return err
}

// Lists the server's tools, keeping the full catalog and the subset Settings allow
func (m *mcpServer) refresh(ctx context.Context, session *mcp.ClientSession) error {
	var catalog []Tool
	var tools []Tool
	taken := map[string]bool{}
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("tools/list: %w", err)
		}
		raw, err := json.Marshal(t.InputSchema)
		if err != nil {
			raw = nil
		}
		schema := normalizeSchema(raw)
		name := modelName(m.spec.GetName(), t.Name, taken)
		entry := Tool{Name: name, Inner: t.Name, Description: t.Description, Schema: schema, ReadOnly: t.Annotations != nil && t.Annotations.ReadOnlyHint}
		catalog = append(catalog, entry)
		if allowed(m.spec.GetAllowedTools(), t.Name, name) {
			tools = append(tools, entry)
		}
	}
	sort.Slice(catalog, func(i, j int) bool { return catalog[i].Name < catalog[j].Name })
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	m.mu.Lock()
	m.catalog = catalog
	m.tools = tools
	m.mu.Unlock()
	return nil
}

// Ensures every tool schema is a valid JSON object schema with a properties map for strict LLM providers.
func normalizeSchema(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	changed := false
	if _, hasType := doc["type"]; !hasType {
		doc["type"] = "object"
		changed = true
	}
	if typ, _ := doc["type"].(string); typ == "object" {
		if _, hasProps := doc["properties"]; !hasProps {
			doc["properties"] = map[string]any{}
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return out
}

// Whether a tool is on the allowed list (matching either its unprefixed MCP name or exposed name); empty allows all.
func allowed(list []string, inner, exposed string) bool {
	if len(list) == 0 {
		return true
	}
	for _, a := range list {
		if a == inner || a == exposed {
			return true
		}
	}
	return false
}

// The name the model calls a server tool by, server plus two underscores plus the cleaned tool name
func modelName(server, tool string, taken map[string]bool) string {
	base := server + Join + toolNameChars.ReplaceAllString(tool, "_")
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s_%d", base, i)
	}
	taken[name] = true
	return name
}

// Runs one tool, the server's answer as parts and its failure as a failed result
func (m *mcpServer) Call(ctx context.Context, c Call) (*Result, error) {
	m.mu.Lock()
	session := m.session
	var inner string
	for _, t := range m.tools {
		if t.Name == c.Name {
			inner = t.Inner
		}
	}
	m.mu.Unlock()
	if session == nil {
		return textResult("The tool server "+m.spec.GetName()+" is not connected right now.", true), fmt.Errorf("tool server %s is not connected", m.spec.GetName())
	}
	if inner == "" {
		return textResult("The tool server "+m.spec.GetName()+" no longer offers "+c.Name+".", true), fmt.Errorf("tool server %s does not offer %s", m.spec.GetName(), c.Name)
	}
	var args map[string]any
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &args); err != nil {
			return textResult("The arguments are not a JSON object.", true), nil
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: inner, Arguments: args})
	if err != nil {
		out := textResult("The tool could not be called: "+err.Error(), true)
		out.Asked = true
		return out, fmt.Errorf("tool server %s, %s: %w", m.spec.GetName(), inner, err)
	}
	out := FromMCP(res)
	out.Asked = true
	return out, nil
}

// FromMCP converts an MCP CallToolResult into a tools.Result, preserving text, image, and audio parts.
func FromMCP(res *mcp.CallToolResult) *Result {
	out := &Result{Failed: res.IsError}
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			out.Parts = append(out.Parts, Part{Type: "text", Text: v.Text})
		case *mcp.ImageContent:
			out.Parts = append(out.Parts, Part{Type: "image", MediaType: v.MIMEType, Data: base64.StdEncoding.EncodeToString(v.Data)})
		case *mcp.AudioContent:
			out.Parts = append(out.Parts, Part{Type: "audio", MediaType: audioFormatOf(v.MIMEType), Data: base64.StdEncoding.EncodeToString(v.Data)})
		case *mcp.EmbeddedResource:
			if v.Resource == nil {
				continue
			}
			switch {
			case v.Resource.Text != "":
				out.Parts = append(out.Parts, Part{Type: "text", Text: v.Resource.Text})
			case strings.HasPrefix(v.Resource.MIMEType, "image/"):
				out.Parts = append(out.Parts, Part{Type: "image", MediaType: v.Resource.MIMEType, Data: base64.StdEncoding.EncodeToString(v.Resource.Blob)})
			case strings.HasPrefix(v.Resource.MIMEType, "audio/"):
				out.Parts = append(out.Parts, Part{Type: "audio", MediaType: audioFormatOf(v.Resource.MIMEType), Data: base64.StdEncoding.EncodeToString(v.Resource.Blob)})
			default:
				out.Parts = append(out.Parts, Part{
					Type:      "resource",
					Text:      "[resource " + v.Resource.URI + " of type " + v.Resource.MIMEType + "]",
					MediaType: v.Resource.MIMEType,
					Data:      base64.StdEncoding.EncodeToString(v.Resource.Blob),
					URI:       v.Resource.URI,
					SizeBytes: uint64(len(v.Resource.Blob)),
				})
			}
		case *mcp.ResourceLink:
			out.Parts = append(out.Parts, Part{
				Type:      "resource",
				Text:      "[resource " + v.URI + "] " + strings.TrimSpace(v.Name+" "+v.Description),
				MediaType: v.MIMEType,
				URI:       v.URI,
				Name:      v.Name,
			})
		}
	}
	if len(out.Parts) == 0 && res.StructuredContent != nil {
		if data, err := json.Marshal(res.StructuredContent); err == nil {
			out.Parts = append(out.Parts, Part{Type: "text", Text: string(data)})
		}
	}
	if len(out.Parts) == 0 {
		out.Parts = []Part{{Type: "text", Text: "The tool answered with nothing."}}
	}
	return out
}

// Normalizes an audio MIME type (e.g. "audio/wav", "audio/mpeg") to the short format name expected by input_audio.
func audioFormatOf(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch mimeType {
	case "audio/wav", "audio/x-wav", "audio/wave", "wav":
		return "wav"
	case "audio/mpeg", "audio/mp3", "mp3":
		return "mp3"
	case "audio/ogg", "ogg":
		return "ogg"
	case "audio/flac", "audio/x-flac", "flac":
		return "flac"
	case "audio/webm", "webm":
		return "webm"
	}
	if after, ok := strings.CutPrefix(mimeType, "audio/"); ok && after != "" {
		return after
	}
	if mimeType != "" {
		return mimeType
	}
	return "wav"
}

// Closes the session, the command with it
func (m *mcpServer) Close() error {
	m.mu.Lock()
	session := m.session
	m.session = nil
	m.mu.Unlock()
	if session != nil {
		return session.Close()
	}
	return nil
}

// Connects an MCP endpoint a request named, for the request alone
func Connect(ctx context.Context, name, endpoint string, headers map[string]string, allowed []string, log *slog.Logger) (*mcpServer, error) {
	spec := &v1.ToolServer{Name: name, Kind: v1.ToolServerKind_TOOL_SERVER_KIND_HTTP, Url: endpoint, Headers: headers, AllowedTools: allowed, Enabled: true}
	m := newMCP(spec, log)
	session, err := m.connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.refresh(ctx, session); err != nil {
		session.Close()
		return nil, err
	}
	m.mu.Lock()
	m.session = session
	m.mu.Unlock()
	return m, nil
}

// Adds fixed headers to every request
type headerTransport struct {
	headers map[string]string
	next    http.RoundTripper
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	return t.next.RoundTrip(req)
}

// Keeps the last bytes written, for a command's stderr
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > stderrKeep {
		t.buf = t.buf[len(t.buf)-stderrKeep:]
	}
	return len(p), nil
}

// ProbeResult summarizes a live connection check against a tool server spec.
type ProbeResult struct {
	Tools         []Tool
	ServerName    string
	ServerVersion string
}

// Probe validates spec and tests connectivity without mutating the registry, returning all discovered tools.
func Probe(ctx context.Context, spec *v1.ToolServer, log *slog.Logger) (*ProbeResult, error) {
	if log == nil {
		log = slog.Default()
	}
	cloneSpec := &v1.ToolServer{}
	if spec != nil {
		cloneSpec = &v1.ToolServer{
			Id:         spec.GetId(),
			Name:       spec.GetName(),
			Enabled:    true,
			Kind:       spec.GetKind(),
			Provider:   spec.GetProvider(),
			SearxngUrl: spec.GetSearxngUrl(),
			BraveKey:   spec.GetBraveKey(),
			Command:    spec.GetCommand(),
			Args:       append([]string(nil), spec.GetArgs()...),
			Env:        cloneStringMap(spec.GetEnv()),
			Url:        spec.GetUrl(),
			Headers:    cloneStringMap(spec.GetHeaders()),
			Local:      spec.GetLocal(),
		}
	}
	if err := CheckServer(cloneSpec, false); err != nil {
		return nil, err
	}
	if cloneSpec.GetName() == "" {
		cloneSpec.Name = "server"
	}
	switch cloneSpec.GetKind() {
	case v1.ToolServerKind_TOOL_SERVER_KIND_SEARCH:
		s, err := newSearch(cloneSpec)
		if err != nil {
			return nil, err
		}
		if _, err := s.provider.search(ctx, searchAsk{Query: "nebu"}); err != nil {
			return nil, err
		}
		return &ProbeResult{Tools: s.Tools(), ServerName: cloneSpec.GetProvider()}, nil
	case v1.ToolServerKind_TOOL_SERVER_KIND_FETCH:
		f := newFetch(cloneSpec)
		return &ProbeResult{Tools: f.Tools(), ServerName: "web_fetch"}, nil
	case v1.ToolServerKind_TOOL_SERVER_KIND_STDIO, v1.ToolServerKind_TOOL_SERVER_KIND_HTTP:
		m := newMCP(cloneSpec, log)
		session, err := m.connect(ctx)
		if err != nil {
			return nil, err
		}
		defer session.Close()
		if err := m.refresh(ctx, session); err != nil {
			return nil, err
		}
		out := &ProbeResult{Tools: m.Catalog()}
		if init := session.InitializeResult(); init != nil && init.ServerInfo != nil {
			out.ServerName = init.ServerInfo.Name
			out.ServerVersion = init.ServerInfo.Version
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unsupported kind %v", ErrServer, cloneSpec.GetKind())
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// The last few non-empty lines written, trimmed and bounded for readable error messages.
func (t *tailWriter) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	const maxLines = 6
	const maxChars = 600
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(string(t.buf)))
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			lines = append(lines, line)
			if len(lines) > maxLines {
				lines = lines[1:]
			}
		}
	}
	joined := strings.Join(lines, " | ")
	if len(joined) > maxChars {
		joined = "…" + joined[len(joined)-maxChars:]
	}
	return joined
}
