package gateway

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestCustomHTTPPathHostAndInvokeRoute(t *testing.T) {
	h := newHarness(t, func(s *setup) {
		s.keys = []string{"secret-key"}
	})

	// Spin up a raw HTTP upstream echoing its received path, query, method, and body.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-Upstream-Path", r.URL.Path)
		w.Header().Set("X-Upstream-Query", r.URL.RawQuery)
		w.Header().Set("X-Upstream-Method", r.Method)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("echo:" + r.URL.Path + ":" + string(body)))
	}))
	defer up.Close()
	_, pStr, _ := net.SplitHostPort(up.Listener.Addr().String())
	upPort, _ := strconv.Atoi(pStr)

	rec := &v1.Instance{Id: "inst-web", Name: "my-app"}
	spec := &v1.CustomRuntimeSpec{
		Id: "my-app",
		Ports: []*v1.CustomPort{
			{Name: "web", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Expose: []*v1.CustomExpose{
			{Port: "web", HttpHost: "app.localhost", Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE},
			{Port: "web", HttpPath: "/predict", StripPrefix: true, Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_GATEWAY},
			{Port: "web", HttpPath: "/predict/v2", StripPrefix: false, Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE},
			{Port: "web", Listen: "127.0.0.1:0", Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE},
		},
	}

	statuses, err := h.g.RegisterCustom(context.Background(), rec, spec, map[string]int{"web": upPort})
	if err != nil {
		t.Fatalf("RegisterCustom: %v", err)
	}
	if len(statuses) != 4 {
		t.Fatalf("expected 4 exposure statuses, got %d: %+v", len(statuses), statuses)
	}
	var dedicatedAddr string
	for _, st := range statuses {
		if st.GetKind() == "listen_http" {
			dedicatedAddr = st.GetTarget()
		}
	}
	if dedicatedAddr == "" {
		t.Fatal("missing listen_http dedicated listener status")
	}

	// 1. Virtual host serves exact root "/" with auth: none.
	req := httptest.NewRequest(http.MethodGet, "http://app.localhost:8080/", nil)
	rw := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(rw, req)
	if rw.Code != http.StatusOK || rw.Header().Get("X-Upstream-Path") != "/" {
		t.Fatalf("http_host root: status=%d path=%q body=%q", rw.Code, rw.Header().Get("X-Upstream-Path"), rw.Body.String())
	}

	// 2. http_path /predict enforces gateway auth when auth=gateway.
	reqUnauth := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/predict/run", strings.NewReader("hi"))
	rwUnauth := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(rwUnauth, reqUnauth)
	if rwUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /predict/run, got %d", rwUnauth.Code)
	}

	// Authenticated request strips prefix /predict -> /run.
	reqAuth := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/predict/run?k=v", strings.NewReader("hi"))
	reqAuth.Header.Set("Authorization", "Bearer secret-key")
	rwAuth := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(rwAuth, reqAuth)
	if rwAuth.Code != http.StatusOK || rwAuth.Header().Get("X-Upstream-Path") != "/run" || rwAuth.Body.String() != "echo:/run:hi" {
		t.Fatalf("http_path stripped: status=%d path=%q body=%q", rwAuth.Code, rwAuth.Header().Get("X-Upstream-Path"), rwAuth.Body.String())
	}

	// 3. Longest prefix /predict/v2 wins over /predict and preserves prefix when strip_prefix=false.
	reqV2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/predict/v2/items", nil)
	rwV2 := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(rwV2, reqV2)
	if rwV2.Code != http.StatusOK || rwV2.Header().Get("X-Upstream-Path") != "/predict/v2/items" {
		t.Fatalf("http_path v2: status=%d path=%q", rwV2.Code, rwV2.Header().Get("X-Upstream-Path"))
	}

	// Segment-boundary check: /predictor must NOT match /predict.
	reqMiss := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/predictor", nil)
	rwMiss := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(rwMiss, reqMiss)
	if rwMiss.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /predictor, got %d", rwMiss.Code)
	}

	// 4. Dedicated HTTP listener serves exact root "/".
	resp, err := http.Get("http://" + dedicatedAddr + "/nested?x=1")
	if err != nil {
		t.Fatalf("dedicated HTTP listener GET: %v", err)
	}
	dBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(dBody) != "echo:/nested:" {
		t.Fatalf("dedicated HTTP listener: status=%d body=%q", resp.StatusCode, string(dBody))
	}

	// 5. InvokeRoute calls the custom target directly with arbitrary method/path/query/body.
	invResp, err := h.g.InvokeRoute(context.Background(), &v1.InvokeRouteRequest{
		Route:  "my-app",
		Method: "PUT",
		Path:   "/custom/op",
		Query:  "a=1",
		Body:   []byte("payload"),
	})
	if err != nil {
		t.Fatalf("InvokeRoute: %v", err)
	}
	if invResp.GetStatus() != 200 || string(invResp.GetBody()) != "echo:/custom/op:payload" {
		t.Fatalf("InvokeRoute response = %+v body=%q", invResp, string(invResp.GetBody()))
	}

	// 6. Unregister removes exposures cleanly.
	h.g.UnregisterCustom("inst-web")
	rwGone := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(rwGone, httptest.NewRequest(http.MethodGet, "http://app.localhost:8080/", nil))
	if rwGone.Body.String() != heartbeat {
		t.Fatalf("expected fallback heartbeat after unregister, got %q", rwGone.Body.String())
	}
}

func TestCustomDedicatedL4TCPAndUDPProxies(t *testing.T) {
	h := newHarness(t)

	// Raw TCP echo server (simulating a game server / binary protocol).
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	_, tcpPortStr, _ := net.SplitHostPort(tcpLn.Addr().String())
	tcpPort, _ := strconv.Atoi(tcpPortStr)

	// Raw UDP echo server.
	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udpConn.WriteTo(buf[:n], addr)
		}
	}()
	_, udpPortStr, _ := net.SplitHostPort(udpConn.LocalAddr().String())
	udpPort, _ := strconv.Atoi(udpPortStr)

	rec := &v1.Instance{Id: "inst-game", Name: "mc"}
	spec := &v1.CustomRuntimeSpec{
		Id: "minecraft",
		Ports: []*v1.CustomPort{
			{Name: "game", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP},
			{Name: "query", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP},
		},
		Expose: []*v1.CustomExpose{
			{Port: "game", Listen: "127.0.0.1:0", Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE},
			{Port: "query", Listen: "127.0.0.1:0", Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE},
		},
	}
	statuses, err := h.g.RegisterCustom(context.Background(), rec, spec, map[string]int{"game": tcpPort, "query": udpPort})
	if err != nil {
		t.Fatalf("RegisterCustom L4: %v", err)
	}
	var proxyTCP, proxyUDP string
	for _, st := range statuses {
		switch st.GetKind() {
		case "listen_tcp":
			proxyTCP = st.GetTarget()
		case "listen_udp":
			proxyUDP = st.GetTarget()
		}
	}
	if proxyTCP == "" || proxyUDP == "" {
		t.Fatalf("missing L4 proxy statuses: %+v", statuses)
	}

	// Verify TCP raw binary echo + live InFlight counting!
	conn, err := net.DialTimeout("tcp", proxyTCP, 2*time.Second)
	if err != nil {
		t.Fatalf("dial TCP proxy: %v", err)
	}
	msg := []byte{0x00, 0x05, 'h', 'e', 'l', 'l', 'o'}
	if _, err := conn.Write(msg); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reply, msg) {
		t.Fatalf("TCP echo = %x, want %x", reply, msg)
	}
	if got := h.g.InFlight("inst-game"); got < 1 {
		t.Fatalf("expected InFlight >= 1 while TCP client connected, got %d", got)
	}
	conn.Close()

	// Verify UDP datagram echo.
	uaddr, _ := net.ResolveUDPAddr("udp", proxyUDP)
	uc, err := net.DialUDP("udp", nil, uaddr)
	if err != nil {
		t.Fatalf("dial UDP proxy: %v", err)
	}
	defer uc.Close()
	_ = uc.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := uc.Write([]byte("ping-udp")); err != nil {
		t.Fatal(err)
	}
	ubuf := make([]byte, 64)
	n, err := uc.Read(ubuf)
	if err != nil {
		t.Fatalf("read UDP echo: %v", err)
	}
	if string(ubuf[:n]) != "ping-udp" {
		t.Fatalf("UDP echo = %q, want ping-udp", string(ubuf[:n]))
	}

	h.g.UnregisterCustom("inst-game")
}
