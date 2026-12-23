package gateway

import (
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/telemetry"
)

// Joins a client's socket to the realtime path of a runtime that holds spoken conversations itself, each side's
// frames passed to the other as they come until either closes
func (g *Gateway) splice(w http.ResponseWriter, r *http.Request, rt *v1.Route) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)
	pool, ok := g.routePool(rt)
	var ep datalayer.Endpoint
	if ok {
		if ready := g.store.Endpoints(pool.ID, datalayer.ReadyAndHealthy); len(ready) > 0 {
			ep = ready[0]
		}
	}
	if ep == nil {
		w.Header().Set("Retry-After", "2")
		client.Error(w, chat.Failure{Status: http.StatusServiceUnavailable, Code: chat.CodeModelUnavailable, Message: "model " + rt.GetName() + " has no ready endpoint, retry shortly"})
		return
	}
	q := r.URL.Query()
	q.Del("ghost")
	q.Set("model", servedName(rt))
	target := url.URL{Scheme: "ws", Host: ep.Address().String(), Path: realtimePath, RawQuery: q.Encode()}
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Subprotocols: []string{realtimeProtocol}, NetDialContext: g.dial}
	up, resp, err := dialer.DialContext(r.Context(), target.String(), nil)
	if err != nil {
		status := http.StatusBadGateway
		if resp != nil {
			status = resp.StatusCode
		}
		client.Error(w, chat.Failure{Status: status, Code: chat.CodeUpstream, Message: "model " + rt.GetName() + " did not open a conversation: " + err.Error()})
		return
	}
	defer up.Close()
	up.SetReadLimit(realtimeMaxEvent)
	upgrader := websocket.Upgrader{Subprotocols: []string{realtimeProtocol}, CheckOrigin: func(r *http.Request) bool { return g.socketOrigin(r) }}
	down, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer down.Close()
	down.SetReadLimit(realtimeMaxEvent)
	if !isGhostRequest(r) && !telemetry.IsGhost(r.Context()) {
		g.log.Info("spoken conversation joined to its runtime", "model", rt.GetName(), "endpoint", ep.Address().String())
	}
	var wg sync.WaitGroup
	pipe := func(from, to *websocket.Conn) {
		defer wg.Done()
		for {
			kind, data, err := from.ReadMessage()
			if err != nil {
				code, text := websocket.CloseNormalClosure, ""
				if ce, ok := err.(*websocket.CloseError); ok && ce.Code != websocket.CloseNoStatusReceived {
					code, text = ce.Code, ce.Text
				}
				to.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
				to.Close()
				return
			}
			to.SetWriteDeadline(time.Now().Add(realtimeWrite))
			if to.WriteMessage(kind, data) != nil {
				from.Close()
				return
			}
		}
	}
	wg.Add(2)
	go pipe(down, up)
	go pipe(up, down)
	wg.Wait()
}
