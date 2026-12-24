package gateway

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

const (
	defaultInvokeTimeout  = 60 * time.Second
	maxInvokeResponseSize = 16 << 20 // 16 MiB
)

// reservedSharedPrefixes are control-plane prefixes that custom http_path exposures on the
// shared listener may never shadow.
var reservedSharedPrefixes = []string{
	"/nebu.v1.",
	"/auth/",
	"/mcp",
	"/livez",
	"/readyz",
	"/metrics",
	"/_runtime/",
}

type customExposure struct {
	instanceID  string
	routeName   string
	portName    string
	protocol    v1.CustomPortProtocol
	upstream    *url.URL
	httpHost    string
	httpPath    string
	stripPrefix bool
	auth        v1.CustomAuthMode
	websocket   bool
	proxy       *httputil.ReverseProxy
}

type customTarget struct {
	instanceID string
	routeName  string
	ports      map[string]int
	protocols  map[string]v1.CustomPortProtocol
	firstHTTP  string
}

type customIngress struct {
	g         *Gateway
	mu        sync.RWMutex
	httpHosts map[string]*customExposure
	httpPaths []*customExposure
	listeners map[string][]*dedicatedListener
	byRoute   map[string]*customTarget
	byInst    map[string][]string // instanceID -> route names registered in byRoute
}

func newCustomIngress(g *Gateway) *customIngress {
	return &customIngress{
		g:         g,
		httpHosts: map[string]*customExposure{},
		listeners: map[string][]*dedicatedListener{},
		byRoute:   map[string]*customTarget{},
		byInst:    map[string][]string{},
	}
}

// RegisterCustom registers all declared HTTP, virtual-host, and dedicated L4 TCP/UDP exposures
// for a running custom instance, returning the active exposure status records.
func (g *Gateway) RegisterCustom(ctx context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec, ports map[string]int) ([]*v1.CustomExposureStatus, error) {
	if g == nil || g.custom == nil {
		return nil, nil
	}
	return g.custom.register(ctx, rec, spec, ports)
}

// UnregisterCustom removes all active dynamic HTTP/host routes and closes dedicated L4/HTTP listeners
// owned by instanceID.
func (g *Gateway) UnregisterCustom(instanceID string) {
	if g == nil || g.custom == nil {
		return
	}
	g.custom.unregister(instanceID)
}

// ServeCustom checks whether r matches a dynamically mounted custom http_host or http_path exposure
// and proxies it full-duplex if matched. Returns false when no custom exposure matched.
func (g *Gateway) ServeCustom(w http.ResponseWriter, r *http.Request) bool {
	if g == nil || g.custom == nil {
		return false
	}
	return g.custom.serveHTTP(w, r)
}

// CustomTargetEndpoint returns the local HTTP base URL for a custom route (or instance ID) and optional named port.
func (g *Gateway) CustomTargetEndpoint(routeOrID, portName string) (baseURL, instanceID string, proto v1.CustomPortProtocol, ok bool) {
	if g == nil || g.custom == nil {
		return "", "", 0, false
	}
	return g.custom.resolveTarget(routeOrID, portName)
}

func (c *customIngress) register(_ context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec, ports map[string]int) ([]*v1.CustomExposureStatus, error) {
	instID := rec.GetId()
	c.unregister(instID)

	protos := map[string]v1.CustomPortProtocol{}
	firstHTTP := ""
	for _, p := range spec.GetPorts() {
		name := cmp.Or(strings.TrimSpace(p.GetName()), "main")
		protos[name] = p.GetProtocol()
		if firstHTTP == "" && isHTTPProto(p.GetProtocol()) {
			firstHTTP = name
		}
	}
	target := &customTarget{
		instanceID: instID,
		routeName:  rec.GetName(),
		ports:      make(map[string]int, len(ports)),
		protocols:  protos,
		firstHTTP:  firstHTTP,
	}
	for k, v := range ports {
		target.ports[k] = v
	}

	routeKeys := []string{instID}
	if rec.GetName() != "" {
		routeKeys = append(routeKeys, rec.GetName())
	}
	for alias := range strings.SplitSeq(rec.GetParams()["alias"], ",") {
		if alias = strings.TrimSpace(alias); alias != "" {
			routeKeys = append(routeKeys, alias)
		}
	}

	var (
		newHosts     = map[string]*customExposure{}
		newPaths     []*customExposure
		newListeners []*dedicatedListener
		statuses     []*v1.CustomExposureStatus
	)
	rollback := func() {
		for _, ln := range newListeners {
			ln.close()
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for _, ex := range spec.GetExpose() {
		pName := strings.TrimSpace(ex.GetPort())
		if pName == "" && len(spec.GetPorts()) > 0 {
			pName = cmp.Or(strings.TrimSpace(spec.GetPorts()[0].GetName()), "main")
		}
		pnum := ports[pName]
		proto := protos[pName]
		if pnum <= 0 && !ex.GetDirect() {
			continue
		}
		wsAllowed := true
		if ex.Websocket != nil {
			wsAllowed = ex.GetWebsocket()
		}
		authMode := ex.GetAuth()
		if authMode == v1.CustomAuthMode_CUSTOM_AUTH_MODE_UNSPECIFIED {
			if proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP || proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP {
				authMode = v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE
			} else {
				authMode = v1.CustomAuthMode_CUSTOM_AUTH_MODE_GATEWAY
			}
		}
		authLabel := "gateway"
		if authMode == v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE {
			authLabel = "none"
		}

		// Virtual host at exact root "/" on the gateway listener.
		if rawHost := strings.TrimSpace(ex.GetHttpHost()); rawHost != "" {
			hostKey := normalizeHost(rawHost)
			if existing, taken := c.httpHosts[hostKey]; taken && existing.instanceID != instID {
				rollback()
				return nil, fmt.Errorf("http_host %q is already claimed by instance %s", hostKey, existing.routeName)
			}
			if _, dup := newHosts[hostKey]; dup {
				rollback()
				return nil, fmt.Errorf("duplicate http_host %q in exposure list", hostKey)
			}
			ce := c.buildHTTPExposure(instID, rec.GetName(), pName, proto, pnum, hostKey, "", false, authMode, wsAllowed)
			newHosts[hostKey] = ce
			statuses = append(statuses, &v1.CustomExposureStatus{
				Port:   pName,
				Kind:   "http_host",
				Target: hostKey,
				Auth:   authLabel,
				Url:    "http://" + hostKey + "/",
			})
		}

		// Arbitrary HTTP path prefix mounted dynamically on the gateway listener.
		if rawPath := strings.TrimSpace(ex.GetHttpPath()); rawPath != "" {
			norm := normalizePathPrefix(rawPath)
			if norm == "/" {
				rollback()
				return nil, fmt.Errorf("http_path %q cannot shadow the shared listener root; use http_host or listen for root /", rawPath)
			}
			for _, res := range reservedSharedPrefixes {
				if strings.HasPrefix(norm, res) || strings.HasPrefix(res, norm+"/") {
					rollback()
					return nil, fmt.Errorf("http_path %q conflicts with reserved control-plane prefix %q", rawPath, res)
				}
			}
			for _, existing := range c.httpPaths {
				if existing.httpPath == norm && existing.instanceID != instID {
					rollback()
					return nil, fmt.Errorf("http_path %q is already claimed by instance %s", norm, existing.routeName)
				}
			}
			ce := c.buildHTTPExposure(instID, rec.GetName(), pName, proto, pnum, "", norm, ex.GetStripPrefix(), authMode, wsAllowed)
			newPaths = append(newPaths, ce)
			statuses = append(statuses, &v1.CustomExposureStatus{
				Port:        pName,
				Kind:        "http_path",
				Target:      norm,
				Auth:        authLabel,
				StripPrefix: ex.GetStripPrefix(),
				Url:         norm,
			})
		}

		// Dedicated listen address (root "/" HTTP/WS/h2c or raw L4 TCP/UDP).
		if listenAddr := strings.TrimSpace(ex.GetListen()); listenAddr != "" {
			if ex.GetDirect() {
				statuses = append(statuses, &v1.CustomExposureStatus{
					Port:   pName,
					Kind:   "listen_direct",
					Target: listenAddr,
					Auth:   "none",
					Url:    directURL(proto, listenAddr),
				})
			} else {
				targetAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(pnum))
				var (
					ln   *dedicatedListener
					lerr error
				)
				switch proto {
				case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP:
					ln, lerr = c.g.startDedicatedTCP(instID, listenAddr, targetAddr)
				case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP:
					ln, lerr = c.g.startDedicatedUDP(instID, listenAddr, targetAddr)
				default:
					ce := c.buildHTTPExposure(instID, rec.GetName(), pName, proto, pnum, "", "", false, authMode, wsAllowed)
					ln, lerr = c.g.startDedicatedHTTP(listenAddr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						c.proxyRequest(ce, w, r)
					}))
				}
				if lerr != nil {
					rollback()
					return nil, fmt.Errorf("listen %s for port %s: %w", listenAddr, pName, lerr)
				}
				if authMode == v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE && !isLoopbackListen(listenAddr) && c.g.log != nil {
					c.g.log.Warn("custom exposure listening without authentication on non-loopback interface",
						"instance", rec.GetName(), "port", pName, "listen", ln.addr, "kind", ln.kind)
				}
				newListeners = append(newListeners, ln)
				statuses = append(statuses, &v1.CustomExposureStatus{
					Port:   pName,
					Kind:   ln.kind,
					Target: ln.addr,
					Auth:   authLabel,
					Url:    directURL(proto, ln.addr),
				})
			}
		}

		if ex.GetModelRoute() {
			statuses = append(statuses, &v1.CustomExposureStatus{
				Port:   pName,
				Kind:   "model_route",
				Target: rec.GetName(),
				Auth:   "gateway",
				Url:    "/v1/*",
			})
		}
	}

	for host, ce := range newHosts {
		c.httpHosts[host] = ce
	}
	if len(newPaths) > 0 {
		c.httpPaths = append(c.httpPaths, newPaths...)
		sort.SliceStable(c.httpPaths, func(i, j int) bool {
			return len(c.httpPaths[i].httpPath) > len(c.httpPaths[j].httpPath)
		})
	}
	if len(newListeners) > 0 {
		c.listeners[instID] = newListeners
	}
	for _, rk := range routeKeys {
		c.byRoute[rk] = target
	}
	c.byInst[instID] = routeKeys
	return statuses, nil
}

func (c *customIngress) unregister(instanceID string) {
	c.mu.Lock()
	for h, ex := range c.httpHosts {
		if ex.instanceID == instanceID {
			delete(c.httpHosts, h)
		}
	}
	if len(c.httpPaths) > 0 {
		kept := c.httpPaths[:0]
		for _, ex := range c.httpPaths {
			if ex.instanceID != instanceID {
				kept = append(kept, ex)
			}
		}
		c.httpPaths = kept
	}
	for _, rk := range c.byInst[instanceID] {
		if cur, ok := c.byRoute[rk]; ok && cur.instanceID == instanceID {
			delete(c.byRoute, rk)
		}
	}
	delete(c.byInst, instanceID)
	lns := c.listeners[instanceID]
	delete(c.listeners, instanceID)
	c.mu.Unlock()

	for _, ln := range lns {
		ln.close()
	}
}

func (c *customIngress) close() {
	c.mu.Lock()
	var all []*dedicatedListener
	for id, lns := range c.listeners {
		all = append(all, lns...)
		delete(c.listeners, id)
	}
	clear(c.httpHosts)
	c.httpPaths = nil
	clear(c.byRoute)
	clear(c.byInst)
	c.mu.Unlock()
	for _, ln := range all {
		ln.close()
	}
}

func (c *customIngress) resolveTarget(routeOrID, portName string) (string, string, v1.CustomPortProtocol, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.byRoute[routeOrID]
	if !ok {
		return "", "", 0, false
	}
	pName := strings.TrimSpace(portName)
	if pName == "" {
		pName = t.firstHTTP
	}
	if pName == "" {
		for k := range t.ports {
			pName = k
			break
		}
	}
	pnum := t.ports[pName]
	if pnum <= 0 {
		return "", t.instanceID, t.protocols[pName], false
	}
	return fmt.Sprintf("http://127.0.0.1:%d", pnum), t.instanceID, t.protocols[pName], true
}

func (c *customIngress) buildHTTPExposure(instanceID, routeName, portName string, proto v1.CustomPortProtocol, port int, httpHost, httpPath string, stripPrefix bool, auth v1.CustomAuthMode, wsAllowed bool) *customExposure {
	target := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
	}
	appProto := datalayer.AppProtocolHTTP
	if proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C || proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC {
		appProto = datalayer.AppProtocolH2C
	}
	rp := &httputil.ReverseProxy{
		Transport:     c.g.transport(appProto, 0, idleUncapped),
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			// Strip client auth credentials and internal nebu headers before forwarding upstream.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Set("X-Nebu-Instance", instanceID)
			if httpPath != "" && stripPrefix {
				pr.Out.Header.Set("X-Forwarded-Prefix", httpPath)
				stripped := strings.TrimPrefix(pr.In.URL.Path, httpPath)
				if stripped == "" || !strings.HasPrefix(stripped, "/") {
					stripped = "/" + stripped
				}
				pr.Out.URL.Path = stripped
				pr.Out.URL.RawPath = ""
			}
			if !wsAllowed {
				pr.Out.Header.Del("Upgrade")
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			http.Error(w, fmt.Sprintf("custom upstream %s unreachable: %v", routeName, err), http.StatusBadGateway)
		},
	}
	return &customExposure{
		instanceID:  instanceID,
		routeName:   routeName,
		portName:    portName,
		protocol:    proto,
		upstream:    target,
		httpHost:    httpHost,
		httpPath:    httpPath,
		stripPrefix: stripPrefix,
		auth:        auth,
		websocket:   wsAllowed,
		proxy:       rp,
	}
}

func (c *customIngress) serveHTTP(w http.ResponseWriter, r *http.Request) bool {
	c.mu.RLock()
	var match *customExposure
	if len(c.httpHosts) > 0 {
		hostKey := normalizeHost(r.Host)
		if ex, ok := c.httpHosts[hostKey]; ok {
			match = ex
		}
	}
	if match == nil && len(c.httpPaths) > 0 {
		// Never shadow reserved control-plane prefixes on the shared listener.
		if !isReservedPath(r.URL.Path) {
			for _, ex := range c.httpPaths {
				if matchPathPrefix(r.URL.Path, ex.httpPath) {
					match = ex
					break
				}
			}
		}
	}
	c.mu.RUnlock()
	if match == nil {
		return false
	}
	c.proxyRequest(match, w, r)
	return true
}

func (c *customIngress) proxyRequest(ex *customExposure, w http.ResponseWriter, r *http.Request) {
	if ex.auth == v1.CustomAuthMode_CUSTOM_AUTH_MODE_GATEWAY {
		if _, ok := c.g.identify(r); !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="nebu"`)
			http.Error(w, "missing or invalid api key, or a credential without the inference scope", http.StatusUnauthorized)
			return
		}
	}
	if !ex.websocket && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket upgrades are disabled on this exposure", http.StatusForbidden)
		return
	}
	c.g.dispatchCount(ex.instanceID).Add(1)
	inflight := c.g.instanceCount(ex.instanceID)
	inflight.Add(1)
	defer inflight.Add(-1)

	_ = http.NewResponseController(w).EnableFullDuplex()
	ex.proxy.ServeHTTP(w, r)
}

// InvokeRoute executes an arbitrary HTTP request against a named route or custom instance,
// returning status, headers, content type, and bounded raw response bytes.
func (g *Gateway) InvokeRoute(ctx context.Context, req *v1.InvokeRouteRequest) (*v1.InvokeRouteResponse, error) {
	route := strings.TrimSpace(req.GetRoute())
	if route == "" {
		return nil, fmt.Errorf("%w: route is required", runtimes.ErrParam)
	}
	method := strings.ToUpper(cmp.Or(strings.TrimSpace(req.GetMethod()), http.MethodPost))
	path := strings.TrimSpace(req.GetPath())
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	timeout := defaultInvokeTimeout
	if secs := req.GetTimeoutSeconds(); secs > 0 {
		timeout = time.Duration(secs) * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		baseURL    string
		instanceID string
		appProto   = datalayer.AppProtocolHTTP
	)

	if u, instID, proto, ok := g.CustomTargetEndpoint(route, req.GetPort()); ok {
		baseURL = u
		instanceID = instID
		if proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C || proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC {
			appProto = datalayer.AppProtocolH2C
		}
	} else {
		// Fall back to standard pool route lookup (supporting wake-on-idle via resolver/pool).
		rv, ok := g.pools.RouteView(route)
		if !ok {
			return nil, fmt.Errorf("route %q not found", route)
		}
		pool, pok := g.routePool(rv)
		if !pok {
			return nil, fmt.Errorf("route %q has no active pool", route)
		}
		appProto = pool.AppProtocol
		var ep datalayer.Endpoint
		for _, cand := range g.store.Endpoints(pool.ID, nil) {
			if cand.Ready() {
				ep = cand
				break
			}
		}
		if ep == nil {
			return nil, fmt.Errorf("route %q has no ready endpoints", route)
		}
		baseURL = "http://" + ep.Address().String()
		instanceID = ep.Labels()[datalayer.LabelInstance]
	}

	fullURL := baseURL + path
	if q := strings.TrimPrefix(strings.TrimSpace(req.GetQuery()), "?"); q != "" {
		fullURL += "?" + q
	}

	var bodyReader io.Reader
	if len(req.GetBody()) > 0 {
		bodyReader = bytes.NewReader(req.GetBody())
	}
	httpReq, err := http.NewRequestWithContext(rctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid request: %v", runtimes.ErrParam, err)
	}
	for k, v := range req.GetHeaders() {
		httpReq.Header.Set(k, v)
	}
	if len(req.GetBody()) > 0 && httpReq.Header.Get("Content-Type") == "" {
		trimmed := bytes.TrimSpace(req.GetBody())
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			httpReq.Header.Set("Content-Type", "application/json")
		}
	}

	if instanceID != "" {
		g.dispatchCount(instanceID).Add(1)
		inflight := g.instanceCount(instanceID)
		inflight.Add(1)
		defer inflight.Add(-1)
	}

	start := time.Now()
	client := &http.Client{Transport: g.transport(appProto, 0, idleUncapped)}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	capBytes := req.GetMaxResponseBytes()
	if capBytes == 0 || capBytes > maxInvokeResponseSize {
		capBytes = maxInvokeResponseSize
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(capBytes)+1))
	if err != nil {
		return nil, err
	}
	truncated := false
	total := uint64(len(raw))
	if uint64(len(raw)) > capBytes {
		raw = raw[:capBytes]
		truncated = true
		if resp.ContentLength > int64(total) {
			total = uint64(resp.ContentLength)
		}
	}
	headers := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		headers[k] = strings.Join(v, ", ")
	}
	return &v1.InvokeRouteResponse{
		Status:      uint32(resp.StatusCode),
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     headers,
		Body:        raw,
		TotalBytes:  total,
		Truncated:   truncated,
		DurationMs:  uint32(time.Since(start).Milliseconds()),
	}, nil
}

func isHTTPProto(p v1.CustomPortProtocol) bool {
	switch p {
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UNSPECIFIED,
		v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP,
		v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C,
		v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC:
		return true
	default:
		return false
	}
}

func normalizeHost(h string) string {
	host, _ := splitHost(strings.TrimSpace(h))
	return strings.ToLower(host)
}

func normalizePathPrefix(p string) string {
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func matchPathPrefix(reqPath, prefix string) bool {
	if reqPath == prefix {
		return true
	}
	if len(reqPath) > len(prefix) && strings.HasPrefix(reqPath, prefix) && reqPath[len(prefix)] == '/' {
		return true
	}
	return false
}

func isReservedPath(p string) bool {
	for _, r := range reservedSharedPrefixes {
		if strings.HasPrefix(p, r) {
			return true
		}
	}
	return false
}

func directURL(proto v1.CustomPortProtocol, addr string) string {
	switch proto {
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP:
		return "tcp://" + addr
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP:
		return "udp://" + addr
	default:
		return "http://" + addr + "/"
	}
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
