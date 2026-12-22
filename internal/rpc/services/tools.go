package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/nickheyer/nebu/internal/mesh"
	"github.com/nickheyer/nebu/internal/tools"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/proto/nebu/v1/nebuv1connect"
	"github.com/nickheyer/nebu/pkg/redact"
	"github.com/nickheyer/nebu/pkg/telemetry"
	"github.com/nickheyer/nebu/pkg/text"
)

const toolPeerTimeout = 5 * time.Second

var _ nebuv1connect.ToolServiceHandler = (*ToolService)(nil)

// Serves tool servers and runs their tools
type ToolService struct {
	tools *tools.Registry
	mesh  *mesh.Manager
	log   *slog.Logger
}

func NewToolService(r *tools.Registry, m *mesh.Manager, log *slog.Logger) *ToolService {
	if log == nil {
		log = slog.Default()
	}
	return &ToolService{tools: r, mesh: m, log: log}
}

// Lists this node's tool servers and every reachable member's when asked, node qualified
func (s *ToolService) ListToolServers(ctx context.Context, req *connect.Request[v1.ListToolServersRequest]) (*connect.Response[v1.ListToolServersResponse], error) {
	out := s.tools.Status()
	if req.Msg.GetMesh() && s.mesh != nil && s.mesh.Joined() {
		self := s.mesh.Self()
		var peers []*v1.Node
		for _, n := range s.mesh.Nodes() {
			if n.GetId() != self && n.GetState() == v1.NodeState_NODE_STATE_READY {
				peers = append(peers, n)
			}
		}
		results := make([][]*v1.ToolServerStatus, len(peers))
		var wg sync.WaitGroup
		for i, n := range peers {
			wg.Add(1)
			go func(i int, n *v1.Node) {
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, toolPeerTimeout)
				defer cancel()
				cl, err := s.mesh.Client(pctx, n.GetId())
				if err != nil {
					s.log.Warn("tool server list: mesh peer dial failed", "node", n.GetId(), "err", err)
					return
				}
				resp, err := nebuv1connect.NewToolServiceClient(cl.HTTP, cl.Base).ListToolServers(pctx, connect.NewRequest(&v1.ListToolServersRequest{}))
				if err != nil {
					s.log.Warn("tool server list: mesh peer query failed", "node", n.GetId(), "err", err)
					return
				}
				for _, st := range resp.Msg.GetServers() {
					st.Server = tools.SanitizeToolServer(st.GetServer())
					st.Error = redact.String(st.GetError())
					st.NodeId, st.Ref = n.GetId(), n.GetId()+"/"+st.GetServer().GetName()
					results[i] = append(results[i], st)
				}
			}(i, n)
		}
		wg.Wait()
		for _, list := range results {
			out = append(out, list...)
		}
	}
	out = match(out, req.Msg.GetQuery(), func(st *v1.ToolServerStatus) []string {
		srv := st.GetServer()
		return []string{srv.GetName(), text.Enum(srv.GetKind()), srv.GetProvider(), srv.GetCommand(), srv.GetUrl(), st.GetNodeId(), st.GetRef()}
	})
	out, next, err := page(out, req.Msg.GetCursor(), req.Msg.GetLimit())
	return reply(&v1.ListToolServersResponse{Servers: out, NextCursor: next}, err)
}

// Runs one tool by the name the model calls it, here or on a member
func (s *ToolService) CallTool(ctx context.Context, req *connect.Request[v1.CallToolRequest]) (*connect.Response[v1.CallToolResponse], error) {
	args := json.RawMessage(req.Msg.GetArguments())
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the arguments are not JSON"))
	}
	start := nowMillis()
	res, err := s.tools.Call(ctx, req.Msg.GetNodeId(), req.Msg.GetName(), args)
	if res == nil {
		return nil, wrap(err)
	}
	if err != nil {
		if !telemetry.IsGhost(ctx) {
			s.log.Warn("tool call returned error with result", "tool", req.Msg.GetName(), "node", req.Msg.GetNodeId(), "err", err)
		}
		res.Failed = true
	}
	return reply(&v1.CallToolResponse{Parts: tools.ToParts(res), Failed: res.Failed, TookMs: uint32(nowMillis() - start)}, nil)
}

func nowMillis() int64 { return time.Now().UnixMilli() }
