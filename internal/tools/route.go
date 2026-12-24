package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	routeServerPrefix  = "route:"
	maxRouteRespBytes  = 16 << 20
	defaultRouteCallTO = 60 * time.Second
	discoverTimeout    = 10 * time.Second
)

var nonToolIdentRe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// RouteDiscoveryOptions configures inbound interface discovery for a live custom runtime instance.
type RouteDiscoveryOptions struct {
	RouteName  string
	InstanceID string
	Spec       *v1.CustomRuntimeSpec
	Ports      map[string]int
	StateDir   string
	SendStdin  func(ctx context.Context, id, input string, waitMs uint32, untilRegex string) ([]string, bool, error)
}

// RouteServer is a dynamic virtual tools.Server bridged from a live custom runtime's
// native MCP endpoint, OpenAPI document, and/or declarative HTTP/stdin/exec operations.
type RouteServer struct {
	name      string
	routeName string
	tools     []Tool
	handlers  map[string]routeOpHandler
	mcpClient *mcp.ClientSession
}

type routeOpHandler func(ctx context.Context, args json.RawMessage) (*Result, error)

// RouteServerName returns the canonical dynamic tool server name for a route ("route:<name>").
func RouteServerName(routeName string) string {
	return routeServerPrefix + strings.TrimSpace(routeName)
}

func (s *RouteServer) Name() string            { return s.name }
func (s *RouteServer) Kind() v1.ToolServerKind { return v1.ToolServerKind_TOOL_SERVER_KIND_HTTP }
func (s *RouteServer) Tools() []Tool           { return append([]Tool(nil), s.tools...) }

func (s *RouteServer) Call(ctx context.Context, c Call) (*Result, error) {
	h, ok := s.handlers[c.Name]
	if !ok {
		return textResult("unknown route tool "+c.Name, true), fmt.Errorf("unknown route tool %s", c.Name)
	}
	res, err := h(ctx, c.Args)
	if res != nil {
		res.Asked = true
	}
	return res, err
}

func (s *RouteServer) Close() error {
	if s.mcpClient != nil {
		return s.mcpClient.Close()
	}
	return nil
}

// DiscoverCustomInterface probes any configured MCP and OpenAPI paths on a live custom runtime
// and compiles declarative operations into both CustomOperationInfo descriptors and a live
// virtual RouteServer ("route:<name>").
func DiscoverCustomInterface(ctx context.Context, opts RouteDiscoveryOptions) (*RouteServer, []*v1.CustomOperationInfo, error) {
	iface := opts.Spec.GetInterface()
	if iface == nil {
		return nil, nil, nil
	}
	expose := true
	if iface.ExposeAsToolServer != nil {
		expose = iface.GetExposeAsToolServer()
	}

	serverName := RouteServerName(opts.RouteName)
	prefix := "route_" + sanitizeToolIdent(opts.RouteName) + Join
	rs := &RouteServer{
		name:      serverName,
		routeName: opts.RouteName,
		handlers:  map[string]routeOpHandler{},
	}
	var ops []*v1.CustomOperationInfo
	seen := map[string]bool{}

	addOp := func(inner, desc, schema string, readOnly bool, transport, method, path, outMedia string, handler routeOpHandler) {
		innerClean := sanitizeToolIdent(inner)
		if innerClean == "" || seen[innerClean] {
			return
		}
		seen[innerClean] = true
		if strings.TrimSpace(schema) == "" || !json.Valid([]byte(schema)) {
			schema = `{"type":"object","properties":{}}`
		}
		fullName := prefix + innerClean
		rs.tools = append(rs.tools, Tool{
			Name:        fullName,
			Inner:       innerClean,
			Description: desc,
			Schema:      json.RawMessage(schema),
			ReadOnly:    readOnly,
		})
		rs.handlers[fullName] = handler
		ops = append(ops, &v1.CustomOperationInfo{
			Name:            innerClean,
			Description:     desc,
			InputSchema:     schema,
			ReadOnly:        readOnly,
			Transport:       transport,
			Method:          method,
			Path:            path,
			OutputMediaType: outMedia,
		})
	}

	// 1. Declarative operations (HTTP, stdin, exec).
	for _, op := range iface.GetOperations() {
		op := op
		switch {
		case op.GetStdinTemplate() != "":
			addOp(
				op.GetName(), op.GetDescription(), op.GetInputSchema(), op.GetReadOnly(),
				"stdin", "", "", "text/plain",
				makeStdinOpHandler(opts, op),
			)
		case len(op.GetExec()) > 0:
			addOp(
				op.GetName(), op.GetDescription(), op.GetInputSchema(), op.GetReadOnly(),
				"exec", "", "", cmp.Or(op.GetOutputMediaType(), "text/plain"),
				makeExecOpHandler(opts, op),
			)
		case op.GetPath() != "":
			pnum := portForName(opts.Spec, opts.Ports, op.GetPort())
			if pnum <= 0 {
				continue
			}
			method := strings.ToUpper(cmp.Or(strings.TrimSpace(op.GetMethod()), http.MethodPost))
			addOp(
				op.GetName(), op.GetDescription(), op.GetInputSchema(), op.GetReadOnly(),
				"http", method, op.GetPath(), op.GetOutputMediaType(),
				makeHTTPOpHandler(fmt.Sprintf("http://127.0.0.1:%d", pnum), method, op.GetPath(), op.GetInputEncoding(), op.GetOutputMediaType(), op.GetTimeoutMs()),
			)
		}
	}

	// 2. Native MCP Streamable HTTP discovery.
	if mcpPath := strings.TrimSpace(iface.GetMcpPath()); mcpPath != "" {
		pnum := portForName(opts.Spec, opts.Ports, iface.GetMcpPort())
		if pnum > 0 {
			if !strings.HasPrefix(mcpPath, "/") {
				mcpPath = "/" + mcpPath
			}
			mcpURL := fmt.Sprintf("http://127.0.0.1:%d%s", pnum, mcpPath)
			dctx, cancel := context.WithTimeout(ctx, discoverTimeout)
			client := mcp.NewClient(&mcp.Implementation{Name: "nebu", Version: "1.0"}, nil)
			sess, err := client.Connect(dctx, &mcp.StreamableClientTransport{Endpoint: mcpURL}, nil)
			if err == nil {
				list, lerr := sess.ListTools(dctx, nil)
				if lerr == nil {
					rs.mcpClient = sess
					for _, t := range list.Tools {
						tName := t.Name
						schemaBytes, _ := json.Marshal(t.InputSchema)
						readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
						addOp(
							tName, t.Description, string(schemaBytes), readOnly,
							"mcp", "POST", mcpPath, "",
							func(cctx context.Context, args json.RawMessage) (*Result, error) {
								var argMap map[string]any
								if len(args) > 0 {
									_ = json.Unmarshal(args, &argMap)
								}
								res, cerr := sess.CallTool(cctx, &mcp.CallToolParams{Name: tName, Arguments: argMap})
								if cerr != nil {
									return textResult("MCP call failed: "+cerr.Error(), true), cerr
								}
								return FromMCP(res), nil
							},
						)
					}
				} else {
					_ = sess.Close()
				}
			}
			cancel()
		}
	}

	// 3. OpenAPI 3.x document discovery.
	if oaPath := strings.TrimSpace(iface.GetOpenapiPath()); oaPath != "" {
		pnum := portForName(opts.Spec, opts.Ports, iface.GetOpenapiPort())
		if pnum > 0 {
			if !strings.HasPrefix(oaPath, "/") {
				oaPath = "/" + oaPath
			}
			base := fmt.Sprintf("http://127.0.0.1:%d", pnum)
			dctx, cancel := context.WithTimeout(ctx, discoverTimeout)
			oaOps, err := probeOpenAPI(dctx, base, oaPath)
			cancel()
			if err == nil {
				for _, o := range oaOps {
					o := o
					addOp(
						o.name, o.description, o.schema, o.readOnly,
						"openapi", o.method, o.path, "",
						makeOpenAPIOpHandler(base, o),
					)
				}
			}
		}
	}

	sort.Slice(rs.tools, func(i, j int) bool { return rs.tools[i].Name < rs.tools[j].Name })
	sort.Slice(ops, func(i, j int) bool { return ops[i].GetName() < ops[j].GetName() })
	if !expose || len(rs.tools) == 0 {
		_ = rs.Close()
		return nil, ops, nil
	}
	return rs, ops, nil
}

func makeStdinOpHandler(opts RouteDiscoveryOptions, op *v1.CustomOperation) routeOpHandler {
	return func(ctx context.Context, raw json.RawMessage) (*Result, error) {
		if opts.SendStdin == nil {
			return textResult("stdin is unavailable for this instance", true), fmt.Errorf("stdin unavailable")
		}
		var data map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &data)
		}
		line, err := renderMapTemplate(op.GetStdinTemplate(), data)
		if err != nil {
			return textResult("stdin template error: "+err.Error(), true), err
		}
		if !strings.HasSuffix(line, "\n") {
			line += "\n"
		}
		waitMs := op.GetWaitMs()
		if waitMs == 0 {
			waitMs = 1500
		}
		lines, _, err := opts.SendStdin(ctx, opts.InstanceID, line, waitMs, op.GetUntilRegex())
		if err != nil {
			return textResult("stdin error: "+err.Error(), true), err
		}
		out := strings.Join(lines, "\n")
		if out == "" {
			out = "sent"
		}
		return textResult(out, false), nil
	}
}

func makeExecOpHandler(opts RouteDiscoveryOptions, op *v1.CustomOperation) routeOpHandler {
	return func(ctx context.Context, raw json.RawMessage) (*Result, error) {
		var data map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &data)
		}
		argv := make([]string, len(op.GetExec()))
		for i, part := range op.GetExec() {
			rendered, err := renderMapTemplate(part, data)
			if err != nil {
				return textResult("exec template error: "+err.Error(), true), err
			}
			argv[i] = rendered
		}
		to := time.Duration(op.GetTimeoutMs()) * time.Millisecond
		if to <= 0 {
			to = 30 * time.Second
		}
		ectx, cancel := context.WithTimeout(ctx, to)
		defer cancel()
		cmd := exec.CommandContext(ectx, argv[0], argv[1:]...)
		if opts.StateDir != "" {
			cmd.Dir = opts.StateDir
		}
		cmd.Env = proc.Environ()
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return textResult(msg, true), err
		}
		return textResult(string(out), false), nil
	}
}

func makeHTTPOpHandler(baseURL, method, pathTmpl, encoding, outMedia string, timeoutMs uint32) routeOpHandler {
	return func(ctx context.Context, raw json.RawMessage) (*Result, error) {
		var data map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &data)
		}
		resolvedPath, err := renderMapTemplate(pathTmpl, data)
		if err != nil {
			return textResult("path template error: "+err.Error(), true), err
		}
		if !strings.HasPrefix(resolvedPath, "/") {
			resolvedPath = "/" + resolvedPath
		}
		reqURL := baseURL + resolvedPath
		var body io.Reader
		contentType := ""

		enc := strings.ToLower(strings.TrimSpace(encoding))
		if enc == "" {
			if method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete {
				enc = "query"
			} else {
				enc = "json"
			}
		}
		switch enc {
		case "query":
			if len(data) > 0 {
				vals := url.Values{}
				for k, v := range data {
					vals.Set(k, fmt.Sprint(v))
				}
				if strings.Contains(reqURL, "?") {
					reqURL += "&" + vals.Encode()
				} else {
					reqURL += "?" + vals.Encode()
				}
			}
		case "raw":
			if s, ok := data["body"].(string); ok {
				body = strings.NewReader(s)
			} else if len(raw) > 0 {
				body = bytes.NewReader(raw)
			}
		case "multipart":
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			for k, v := range data {
				_ = mw.WriteField(k, fmt.Sprint(v))
			}
			_ = mw.Close()
			body = &buf
			contentType = mw.FormDataContentType()
		default: // json
			if len(raw) == 0 {
				raw = json.RawMessage("{}")
			}
			body = bytes.NewReader(raw)
			contentType = "application/json"
		}

		to := time.Duration(timeoutMs) * time.Millisecond
		if to <= 0 {
			to = defaultRouteCallTO
		}
		rctx, cancel := context.WithTimeout(ctx, to)
		defer cancel()
		req, err := http.NewRequestWithContext(rctx, method, reqURL, body)
		if err != nil {
			return textResult("request build error: "+err.Error(), true), err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		return execHTTPToResult(req, outMedia)
	}
}

func execHTTPToResult(req *http.Request, forcedMedia string) (*Result, error) {
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return textResult("upstream error: "+err.Error(), true), err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRouteRespBytes))
	if err != nil {
		return textResult("read response error: "+err.Error(), true), err
	}
	failed := resp.StatusCode >= 400
	ct := cmp.Or(strings.TrimSpace(forcedMedia), resp.Header.Get("Content-Type"))
	mediaType, _, _ := mime.ParseMediaType(ct)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}

	switch {
	case failed, strings.HasPrefix(mediaType, "text/"), mediaType == "application/json", strings.HasSuffix(mediaType, "+json"), mediaType == "application/xml":
		return &Result{
			Parts:  []Part{{Type: "text", Text: string(raw), MediaType: mediaType}},
			Failed: failed,
		}, nil
	case strings.HasPrefix(mediaType, "image/"):
		return &Result{
			Parts: []Part{{
				Type:      "image",
				MediaType: mediaType,
				Data:      base64.StdEncoding.EncodeToString(raw),
				SizeBytes: uint64(len(raw)),
			}},
		}, nil
	case strings.HasPrefix(mediaType, "audio/"):
		return &Result{
			Parts: []Part{{
				Type:      "audio",
				MediaType: audioFormatOf(mediaType),
				Data:      base64.StdEncoding.EncodeToString(raw),
				SizeBytes: uint64(len(raw)),
			}},
		}, nil
	default:
		return &Result{
			Parts: []Part{{
				Type:      "resource",
				Text:      fmt.Sprintf("[binary response %s, %d bytes]", mediaType, len(raw)),
				MediaType: mediaType,
				Data:      base64.StdEncoding.EncodeToString(raw),
				SizeBytes: uint64(len(raw)),
			}},
		}, nil
	}
}

type openAPIOp struct {
	name        string
	description string
	method      string
	path        string
	schema      string
	readOnly    bool
	pathParams  []string
	queryParams []string
	hasBody     bool
}

func probeOpenAPI(ctx context.Context, baseURL, docPath string) ([]openAPIOp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+docPath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("openapi %s returned %d", docPath, resp.StatusCode)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&doc); err != nil {
		return nil, err
	}
	var ops []openAPIOp
	for p, methods := range doc.Paths {
		for m, rawOp := range methods {
			method := strings.ToUpper(m)
			switch method {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			default:
				continue
			}
			var spec struct {
				OperationID string `json:"operationId"`
				Summary     string `json:"summary"`
				Description string `json:"description"`
				Parameters  []struct {
					Name        string          `json:"name"`
					In          string          `json:"in"`
					Required    bool            `json:"required"`
					Description string          `json:"description"`
					Schema      json.RawMessage `json:"schema"`
				} `json:"parameters"`
				RequestBody *struct {
					Content map[string]struct {
						Schema json.RawMessage `json:"schema"`
					} `json:"content"`
				} `json:"requestBody"`
			}
			if err := json.Unmarshal(rawOp, &spec); err != nil {
				continue
			}
			opName := spec.OperationID
			if opName == "" {
				opName = strings.ToLower(method) + "_" + strings.Trim(nonToolIdentRe.ReplaceAllString(p, "_"), "_")
			}
			desc := cmp.Or(strings.TrimSpace(spec.Summary), strings.TrimSpace(spec.Description), method+" "+p)

			props := map[string]any{}
			var required []string
			var pathParams, queryParams []string
			for _, prm := range spec.Parameters {
				if prm.In != "path" && prm.In != "query" {
					continue
				}
				if prm.In == "path" {
					pathParams = append(pathParams, prm.Name)
				} else {
					queryParams = append(queryParams, prm.Name)
				}
				var pSchema map[string]any
				if len(prm.Schema) > 0 {
					_ = json.Unmarshal(prm.Schema, &pSchema)
				}
				if pSchema == nil {
					pSchema = map[string]any{"type": "string"}
				}
				if prm.Description != "" {
					pSchema["description"] = prm.Description
				}
				props[prm.Name] = pSchema
				if prm.Required {
					required = append(required, prm.Name)
				}
			}
			hasBody := false
			if spec.RequestBody != nil {
				if jc, ok := spec.RequestBody.Content["application/json"]; ok && len(jc.Schema) > 0 {
					hasBody = true
					var bSchema map[string]any
					if json.Unmarshal(jc.Schema, &bSchema) == nil {
						if bProps, ok := bSchema["properties"].(map[string]any); ok {
							for k, v := range bProps {
								props[k] = v
							}
							if bReq, ok := bSchema["required"].([]any); ok {
								for _, r := range bReq {
									if rs, ok := r.(string); ok {
										required = append(required, rs)
									}
								}
							}
						} else {
							props["body"] = bSchema
						}
					}
				}
			}
			schemaObj := map[string]any{
				"type":       "object",
				"properties": props,
			}
			if len(required) > 0 {
				schemaObj["required"] = required
			}
			sb, _ := json.Marshal(schemaObj)
			ops = append(ops, openAPIOp{
				name:        opName,
				description: desc,
				method:      method,
				path:        p,
				schema:      string(sb),
				readOnly:    method == http.MethodGet,
				pathParams:  pathParams,
				queryParams: queryParams,
				hasBody:     hasBody,
			})
		}
	}
	return ops, nil
}

func makeOpenAPIOpHandler(baseURL string, op openAPIOp) routeOpHandler {
	return func(ctx context.Context, raw json.RawMessage) (*Result, error) {
		var data map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &data)
		}
		if data == nil {
			data = map[string]any{}
		}
		used := map[string]bool{}
		p := op.path
		for _, k := range op.pathParams {
			if v, ok := data[k]; ok {
				p = strings.ReplaceAll(p, "{"+k+"}", url.PathEscape(fmt.Sprint(v)))
				used[k] = true
			}
		}
		vals := url.Values{}
		for _, k := range op.queryParams {
			if v, ok := data[k]; ok {
				vals.Set(k, fmt.Sprint(v))
				used[k] = true
			}
		}
		reqURL := baseURL + p
		if len(vals) > 0 {
			reqURL += "?" + vals.Encode()
		}
		var body io.Reader
		ct := ""
		if op.hasBody {
			if b, ok := data["body"]; ok && len(data)-len(used) == 1 {
				bs, _ := json.Marshal(b)
				body = bytes.NewReader(bs)
			} else {
				rest := map[string]any{}
				for k, v := range data {
					if !used[k] {
						rest[k] = v
					}
				}
				bs, _ := json.Marshal(rest)
				body = bytes.NewReader(bs)
			}
			ct = "application/json"
		}
		rctx, cancel := context.WithTimeout(ctx, defaultRouteCallTO)
		defer cancel()
		req, err := http.NewRequestWithContext(rctx, op.method, reqURL, body)
		if err != nil {
			return textResult("request error: "+err.Error(), true), err
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		return execHTTPToResult(req, "")
	}
}

func portForName(spec *v1.CustomRuntimeSpec, ports map[string]int, name string) int {
	name = strings.TrimSpace(name)
	if name != "" {
		return ports[name]
	}
	if spec != nil && len(spec.GetPorts()) > 0 {
		return ports[cmp.Or(strings.TrimSpace(spec.GetPorts()[0].GetName()), "main")]
	}
	for _, p := range ports {
		if p > 0 {
			return p
		}
	}
	return 0
}

func sanitizeToolIdent(s string) string {
	s = strings.Trim(nonToolIdentRe.ReplaceAllString(strings.TrimSpace(s), "_"), "_")
	return s
}

func renderMapTemplate(tmpl string, data map[string]any) (string, error) {
	if !strings.Contains(tmpl, "{{") {
		return tmpl, nil
	}
	t, err := template.New("op").Option("missingkey=zero").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
