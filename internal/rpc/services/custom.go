package services

import (
	"context"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/slots"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

var _ nebuv1connect.CustomRuntimeServiceHandler = (*CustomRuntimeService)(nil)

// CustomRuntimeService serves declarative custom runtime specs, bundle files, slot workspaces,
// and generic HTTP route invocation over ConnectRPC.
type CustomRuntimeService struct {
	custom  *custom.Manager
	slots   *slots.Manager
	gateway *gateway.Gateway
}

// NewCustomRuntimeService constructs a CustomRuntimeService handler.
func NewCustomRuntimeService(c *custom.Manager, s *slots.Manager, g *gateway.Gateway) *CustomRuntimeService {
	return &CustomRuntimeService{custom: c, slots: s, gateway: g}
}

func (s *CustomRuntimeService) ListCustomRuntimes(_ context.Context, req *connect.Request[v1.ListCustomRuntimesRequest]) (*connect.Response[v1.ListCustomRuntimesResponse], error) {
	if s.custom == nil {
		return reply(&v1.ListCustomRuntimesResponse{}, nil)
	}
	list := s.custom.List()
	list = match(list, req.Msg.GetQuery(), func(r *v1.CustomRuntime) []string {
		return []string{r.GetId(), r.GetSpec().GetName(), r.GetSpec().GetDescription(), r.GetSpecPath(), r.GetError()}
	})
	return reply(&v1.ListCustomRuntimesResponse{
		Runtimes:  list,
		CustomDir: s.custom.Dir,
		WatchDirs: s.custom.WatchDirsList(),
	}, nil)
}

func (s *CustomRuntimeService) GetCustomRuntime(_ context.Context, req *connect.Request[v1.GetCustomRuntimeRequest]) (*connect.Response[v1.GetCustomRuntimeResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrUnknownCustomRuntime)
	}
	rec, err := s.custom.Get(req.Msg.GetId())
	return reply(&v1.GetCustomRuntimeResponse{Runtime: rec}, err)
}

func (s *CustomRuntimeService) PutCustomRuntime(ctx context.Context, req *connect.Request[v1.PutCustomRuntimeRequest]) (*connect.Response[v1.PutCustomRuntimeResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrInvalid)
	}
	rec, err := s.custom.Put(ctx, req.Msg)
	return reply(&v1.PutCustomRuntimeResponse{Runtime: rec}, err)
}

func (s *CustomRuntimeService) DeleteCustomRuntime(ctx context.Context, req *connect.Request[v1.DeleteCustomRuntimeRequest]) (*connect.Response[v1.DeleteCustomRuntimeResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrUnknownCustomRuntime)
	}
	rec, err := s.custom.Delete(ctx, req.Msg.GetId(), req.Msg.GetForce())
	return reply(&v1.DeleteCustomRuntimeResponse{Runtime: rec}, err)
}

func (s *CustomRuntimeService) PreviewCustomRuntime(ctx context.Context, req *connect.Request[v1.PreviewCustomRuntimeRequest]) (*connect.Response[v1.PreviewCustomRuntimeResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrInvalid)
	}
	resp, err := s.custom.Preview(ctx, req.Msg)
	return reply(resp, err)
}

func (s *CustomRuntimeService) ListRuntimeFiles(_ context.Context, req *connect.Request[v1.ListRuntimeFilesRequest]) (*connect.Response[v1.ListRuntimeFilesResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrUnknownCustomRuntime)
	}
	root, files, err := s.custom.ListRuntimeFiles(req.Msg.GetRuntimeId(), req.Msg.GetPrefix())
	return reply(&v1.ListRuntimeFilesResponse{Root: root, Files: files}, err)
}

func (s *CustomRuntimeService) ReadRuntimeFile(_ context.Context, req *connect.Request[v1.ReadRuntimeFileRequest]) (*connect.Response[v1.ReadRuntimeFileResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrUnknownCustomRuntime)
	}
	path, content, total, trunc, execBit, err := s.custom.ReadRuntimeFile(req.Msg.GetRuntimeId(), req.Msg.GetPath(), req.Msg.GetMaxBytes())
	return reply(&v1.ReadRuntimeFileResponse{
		Path:       path,
		Content:    content,
		TotalBytes: total,
		Truncated:  trunc,
		Executable: execBit,
	}, err)
}

func (s *CustomRuntimeService) PutRuntimeFile(_ context.Context, req *connect.Request[v1.PutRuntimeFileRequest]) (*connect.Response[v1.PutRuntimeFileResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrUnknownCustomRuntime)
	}
	f, err := s.custom.PutRuntimeFile(req.Msg.GetRuntimeId(), req.Msg.GetPath(), req.Msg.GetContent(), req.Msg.GetExecutable())
	return reply(&v1.PutRuntimeFileResponse{File: f}, err)
}

func (s *CustomRuntimeService) DeleteRuntimeFile(_ context.Context, req *connect.Request[v1.DeleteRuntimeFileRequest]) (*connect.Response[v1.DeleteRuntimeFileResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrUnknownCustomRuntime)
	}
	path, err := s.custom.DeleteRuntimeFile(req.Msg.GetRuntimeId(), req.Msg.GetPath())
	return reply(&v1.DeleteRuntimeFileResponse{Path: path}, err)
}

// resolveSlotKey resolves a slot ID or slot name to its canonical slot ID so renaming a slot
// never orphans its persistent workspace directory.
func (s *CustomRuntimeService) resolveSlotKey(idOrName string) string {
	if s.slots != nil {
		if sl, _, err := s.slots.Get(idOrName); err == nil && sl.GetId() != "" {
			return sl.GetId()
		}
	}
	return idOrName
}

func (s *CustomRuntimeService) ListSlotFiles(_ context.Context, req *connect.Request[v1.ListSlotFilesRequest]) (*connect.Response[v1.ListSlotFilesResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrInvalid)
	}
	root, files, err := s.custom.ListSlotFiles(s.resolveSlotKey(req.Msg.GetSlotId()), req.Msg.GetPrefix())
	return reply(&v1.ListSlotFilesResponse{Root: root, Files: files}, err)
}

func (s *CustomRuntimeService) ReadSlotFile(_ context.Context, req *connect.Request[v1.ReadSlotFileRequest]) (*connect.Response[v1.ReadSlotFileResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrInvalid)
	}
	path, content, total, trunc, execBit, err := s.custom.ReadSlotFile(s.resolveSlotKey(req.Msg.GetSlotId()), req.Msg.GetPath(), req.Msg.GetMaxBytes())
	return reply(&v1.ReadSlotFileResponse{
		Path:       path,
		Content:    content,
		TotalBytes: total,
		Truncated:  trunc,
		Executable: execBit,
	}, err)
}

func (s *CustomRuntimeService) PutSlotFile(_ context.Context, req *connect.Request[v1.PutSlotFileRequest]) (*connect.Response[v1.PutSlotFileResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrInvalid)
	}
	f, err := s.custom.PutSlotFile(s.resolveSlotKey(req.Msg.GetSlotId()), req.Msg.GetPath(), req.Msg.GetContent(), req.Msg.GetExecutable())
	return reply(&v1.PutSlotFileResponse{File: f}, err)
}

func (s *CustomRuntimeService) DeleteSlotFile(_ context.Context, req *connect.Request[v1.DeleteSlotFileRequest]) (*connect.Response[v1.DeleteSlotFileResponse], error) {
	if s.custom == nil {
		return nil, wrap(custom.ErrInvalid)
	}
	path, err := s.custom.DeleteSlotFile(s.resolveSlotKey(req.Msg.GetSlotId()), req.Msg.GetPath())
	return reply(&v1.DeleteSlotFileResponse{Path: path}, err)
}

func (s *CustomRuntimeService) InvokeRoute(ctx context.Context, req *connect.Request[v1.InvokeRouteRequest]) (*connect.Response[v1.InvokeRouteResponse], error) {
	if s.gateway == nil {
		return nil, connect.NewError(connect.CodeUnavailable, custom.ErrInvalid)
	}
	resp, err := s.gateway.InvokeRoute(ctx, req.Msg)
	return reply(resp, err)
}
