package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	udpSessionIdle  = 60 * time.Second
	udpBufferBytes  = 64 * 1024
	tcpDialTimeout  = 5 * time.Second
	tcpCloseTimeout = 5 * time.Second
)

// dedicatedListener owns a dedicated host bind address for one custom exposure
// (either an HTTP/WS/h2c root server, a raw L4 TCP proxy, or a raw L4 UDP session proxy).
type dedicatedListener struct {
	addr  string
	kind  string
	close func()
}

// startDedicatedHTTP binds addr and serves exact root "/" directly to handler.
func (g *Gateway) startDedicatedHTTP(addr string, handler http.Handler) (*dedicatedListener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		Protocols:         p,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && g.log != nil {
			g.log.Warn("custom HTTP listener stopped", "addr", ln.Addr().String(), "err", err)
		}
	}()
	actual := ln.Addr().String()
	return &dedicatedListener{
		addr: actual,
		kind: "listen_http",
		close: func() {
			ctx, cancel := context.WithTimeout(context.Background(), tcpCloseTimeout)
			defer cancel()
			_ = srv.Shutdown(ctx)
		},
	}, nil
}

// startDedicatedTCP binds addr and proxies raw TCP connections full-duplex to target,
// tracking active connections on the instance's InFlight and Dispatched counters.
func (g *Gateway) startDedicatedTCP(instanceID, addr, target string) (*dedicatedListener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	var closed atomic.Bool
	var mu sync.Mutex
	conns := map[net.Conn]struct{}{}
	track := func(c net.Conn, add bool) {
		mu.Lock()
		if add {
			conns[c] = struct{}{}
		} else {
			delete(conns, c)
		}
		mu.Unlock()
	}

	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				if !closed.Load() && g.log != nil {
					g.log.Warn("custom TCP listener accept failed", "addr", ln.Addr().String(), "err", err)
				}
				return
			}
			go func(c net.Conn) {
				track(c, true)
				defer track(c, false)
				defer c.Close()

				g.dispatchCount(instanceID).Add(1)
				inflight := g.instanceCount(instanceID)
				inflight.Add(1)
				defer inflight.Add(-1)

				up, err := net.DialTimeout("tcp", target, tcpDialTimeout)
				if err != nil {
					return
				}
				track(up, true)
				defer track(up, false)
				defer up.Close()

				done := make(chan struct{}, 2)
				copyHalf := func(dst, src net.Conn) {
					_, _ = io.Copy(dst, src)
					if tc, ok := dst.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
					done <- struct{}{}
				}
				go copyHalf(up, c)
				go copyHalf(c, up)
				<-done
				<-done
			}(client)
		}
	}()

	actual := ln.Addr().String()
	return &dedicatedListener{
		addr: actual,
		kind: "listen_tcp",
		close: func() {
			closed.Store(true)
			_ = ln.Close()
			mu.Lock()
			for c := range conns {
				_ = c.Close()
			}
			mu.Unlock()
		},
	}, nil
}

// startDedicatedUDP binds addr and forwards UDP datagrams to target with per-client sessions,
// tracking active sessions on the instance's InFlight and Dispatched counters.
func (g *Gateway) startDedicatedUDP(instanceID, addr, target string) (*dedicatedListener, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	targetAddr, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}

	type udpSession struct {
		client   net.Addr
		upstream *net.UDPConn
		lastUsed atomic.Int64
	}

	var closed atomic.Bool
	var mu sync.Mutex
	sessions := map[string]*udpSession{}
	stopReap := make(chan struct{})

	dropSession := func(key string, s *udpSession) {
		mu.Lock()
		cur, ok := sessions[key]
		if ok && cur == s {
			delete(sessions, key)
			g.instanceCount(instanceID).Add(-1)
		}
		mu.Unlock()
		_ = s.upstream.Close()
	}

	// Reap idle UDP sessions.
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stopReap:
				return
			case now := <-tick.C:
				cutoff := now.Add(-udpSessionIdle).UnixNano()
				var stale []struct {
					k string
					s *udpSession
				}
				mu.Lock()
				for k, s := range sessions {
					if s.lastUsed.Load() < cutoff {
						stale = append(stale, struct {
							k string
							s *udpSession
						}{k, s})
					}
				}
				mu.Unlock()
				for _, item := range stale {
					dropSession(item.k, item.s)
				}
			}
		}
	}()

	go func() {
		buf := make([]byte, udpBufferBytes)
		for {
			n, clientAddr, err := pc.ReadFrom(buf)
			if err != nil {
				if !closed.Load() && g.log != nil {
					g.log.Warn("custom UDP listener read failed", "addr", pc.LocalAddr().String(), "err", err)
				}
				return
			}
			key := clientAddr.String()
			mu.Lock()
			sess, ok := sessions[key]
			if !ok {
				up, derr := net.DialUDP("udp", nil, targetAddr)
				if derr != nil {
					mu.Unlock()
					continue
				}
				sess = &udpSession{client: clientAddr, upstream: up}
				sess.lastUsed.Store(time.Now().UnixNano())
				sessions[key] = sess
				g.dispatchCount(instanceID).Add(1)
				g.instanceCount(instanceID).Add(1)
				go func(k string, s *udpSession) {
					rbuf := make([]byte, udpBufferBytes)
					for {
						rn, rerr := s.upstream.Read(rbuf)
						if rerr != nil {
							dropSession(k, s)
							return
						}
						s.lastUsed.Store(time.Now().UnixNano())
						_, _ = pc.WriteTo(rbuf[:rn], s.client)
					}
				}(key, sess)
			}
			mu.Unlock()
			sess.lastUsed.Store(time.Now().UnixNano())
			_, _ = sess.upstream.Write(buf[:n])
		}
	}()

	actual := pc.LocalAddr().String()
	return &dedicatedListener{
		addr: actual,
		kind: "listen_udp",
		close: func() {
			closed.Store(true)
			close(stopReap)
			_ = pc.Close()
			mu.Lock()
			for k, s := range sessions {
				delete(sessions, k)
				g.instanceCount(instanceID).Add(-1)
				_ = s.upstream.Close()
			}
			mu.Unlock()
		},
	}, nil
}
