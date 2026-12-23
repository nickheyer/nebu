package services

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

var _ nebuv1connect.ChatServiceHandler = (*ChatService)(nil)

// Serves each account's saved conversations
type ChatService struct {
	chats  *chats.Manager
	guard  *auth.Guard
	videos Videos
	traces Traces
}

// What holds finished videos, the gateway: a video's bytes as the caller the headers name may read them
type Videos interface {
	VideoContent(ctx context.Context, header http.Header, id string) ([]byte, error)
}

// What purges gateway request traces belonging to a caller, the gateway's trace recorder
type Traces interface {
	Delete(ctx context.Context, viewer gateway.Viewer, ids []string) error
}

func NewChatService(m *chats.Manager, guard *auth.Guard, videos Videos, traces ...Traces) *ChatService {
	var tr Traces
	for _, t := range traces {
		if t != nil {
			tr = t
			break
		}
	}
	return &ChatService{chats: m, guard: guard, videos: videos, traces: tr}
}

// The store behind the request's credential
func (s *ChatService) owner(h http.Header) db.ChatOwner {
	id, _ := s.guard.Identify(h)
	return chats.OwnerOf(id)
}

// The traces a caller may purge, every account's when the API runs without auth or the caller is an admin
func (s *ChatService) viewer(h http.Header) (gateway.Viewer, error) {
	if s.guard == nil || !s.guard.Enabled() {
		return gateway.Viewer{All: true}, nil
	}
	id, ok := s.guard.Identify(h)
	if !ok {
		return gateway.Viewer{}, connect.NewError(connect.CodeUnauthenticated, s.guard.Err())
	}
	return gateway.Viewer{Owner: id.Owner(), All: id.Admin()}, nil
}

func (s *ChatService) ListConversations(ctx context.Context, req *connect.Request[v1.ListConversationsRequest]) (*connect.Response[v1.ListConversationsResponse], error) {
	list, err := s.chats.List(ctx, s.owner(req.Header()))
	if err != nil {
		return nil, wrap(err)
	}
	list = match(list, req.Msg.GetQuery(), func(c *v1.Conversation) []string { return []string{c.GetTitle(), c.GetModel()} })
	list, next, err := page(list, req.Msg.GetCursor(), req.Msg.GetLimit())
	return reply(&v1.ListConversationsResponse{Conversations: list, NextCursor: next}, err)
}

func (s *ChatService) GetConversation(ctx context.Context, req *connect.Request[v1.GetConversationRequest]) (*connect.Response[v1.GetConversationResponse], error) {
	c, err := s.chats.Get(ctx, s.owner(req.Header()), req.Msg.GetId())
	return reply(&v1.GetConversationResponse{Conversation: c}, err)
}

func (s *ChatService) PutConversation(ctx context.Context, req *connect.Request[v1.PutConversationRequest]) (*connect.Response[v1.PutConversationResponse], error) {
	c, err := s.chats.Put(ctx, s.owner(req.Header()), req.Msg.GetConversation())
	return reply(&v1.PutConversationResponse{Conversation: c}, err)
}

func (s *ChatService) RenameConversation(ctx context.Context, req *connect.Request[v1.RenameConversationRequest]) (*connect.Response[v1.RenameConversationResponse], error) {
	c, err := s.chats.Rename(ctx, s.owner(req.Header()), req.Msg.GetId(), req.Msg.GetTitle())
	return reply(&v1.RenameConversationResponse{Conversation: c}, err)
}

func (s *ChatService) DeleteConversation(ctx context.Context, req *connect.Request[v1.DeleteConversationRequest]) (*connect.Response[v1.DeleteConversationResponse], error) {
	var viewer gateway.Viewer
	if req.Msg.GetDeleteTraces() && s.traces != nil {
		var err error
		if viewer, err = s.viewer(req.Header()); err != nil {
			return nil, err
		}
	}
	traceIDs, err := s.chats.DeleteWithTraces(ctx, s.owner(req.Header()), req.Msg.GetId())
	if err != nil {
		return reply(&v1.DeleteConversationResponse{}, err)
	}
	if req.Msg.GetDeleteTraces() && s.traces != nil {
		ids := append(traceIDs, req.Msg.GetExtraTraceIds()...)
		if len(ids) > 0 {
			if err := s.traces.Delete(ctx, viewer, ids); err != nil {
				return nil, wrap(err)
			}
		}
	}
	return reply(&v1.DeleteConversationResponse{}, nil)
}

func (s *ChatService) DeleteTurn(ctx context.Context, req *connect.Request[v1.DeleteTurnRequest]) (*connect.Response[v1.DeleteTurnResponse], error) {
	var viewer gateway.Viewer
	if req.Msg.GetDeleteTraces() && s.traces != nil {
		var err error
		if viewer, err = s.viewer(req.Header()); err != nil {
			return nil, err
		}
	}
	c, traceIDs, err := s.chats.DeleteTurnWithTraces(ctx, s.owner(req.Header()), req.Msg.GetId(), req.Msg.GetTurnId())
	if err != nil {
		return reply(&v1.DeleteTurnResponse{Conversation: c}, err)
	}
	if req.Msg.GetDeleteTraces() && s.traces != nil && len(traceIDs) > 0 {
		if err := s.traces.Delete(ctx, viewer, traceIDs); err != nil {
			return nil, wrap(err)
		}
	}
	return reply(&v1.DeleteTurnResponse{Conversation: c}, nil)
}

func (s *ChatService) EditTurn(ctx context.Context, req *connect.Request[v1.EditTurnRequest]) (*connect.Response[v1.EditTurnResponse], error) {
	c, err := s.chats.EditTurn(ctx, s.owner(req.Header()), req.Msg.GetId(), req.Msg.GetTurnId(), req.Msg.GetText())
	return reply(&v1.EditTurnResponse{Conversation: c}, err)
}

func (s *ChatService) RetryTurn(ctx context.Context, req *connect.Request[v1.RetryTurnRequest]) (*connect.Response[v1.RetryTurnResponse], error) {
	c, err := s.chats.RetryTurn(ctx, s.owner(req.Header()), req.Msg.GetId(), req.Msg.GetTurnId())
	return reply(&v1.RetryTurnResponse{Conversation: c}, err)
}

// Stores a file from the bytes sent, or from a finished video the gateway holds. A video made here is tens of megabytes,
// and sent back up from the browser that just downloaded it, it outlasts the read timeout of a proxy in front of nebu
func (s *ChatService) PutChatFile(ctx context.Context, req *connect.Request[v1.PutChatFileRequest]) (*connect.Response[v1.PutChatFileResponse], error) {
	data := req.Msg.GetData()
	if id := req.Msg.GetVideo(); id != "" {
		if s.videos == nil {
			return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this daemon runs no gateway to hold a video"))
		}
		held, err := s.videos.VideoContent(ctx, req.Header(), id)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		data = held
	}
	f, err := s.chats.PutFile(ctx, s.owner(req.Header()), req.Msg.GetFile(), data)
	return reply(&v1.PutChatFileResponse{File: f}, err)
}

func (s *ChatService) GetChatFile(ctx context.Context, req *connect.Request[v1.GetChatFileRequest]) (*connect.Response[v1.GetChatFileResponse], error) {
	f, data, err := s.chats.GetFile(ctx, s.owner(req.Header()), req.Msg.GetId())
	return reply(&v1.GetChatFileResponse{File: f, Data: data}, err)
}

func (s *ChatService) DeleteChatFiles(ctx context.Context, req *connect.Request[v1.DeleteChatFilesRequest]) (*connect.Response[v1.DeleteChatFilesResponse], error) {
	return reply(&v1.DeleteChatFilesResponse{}, s.chats.DeleteFiles(ctx, s.owner(req.Header()), req.Msg.GetIds()))
}

func (s *ChatService) DeleteChatTraces(ctx context.Context, req *connect.Request[v1.DeleteChatTracesRequest]) (*connect.Response[v1.DeleteChatTracesResponse], error) {
	if s.traces == nil {
		return reply(&v1.DeleteChatTracesResponse{}, nil)
	}
	viewer, err := s.viewer(req.Header())
	if err != nil {
		return nil, err
	}
	return reply(&v1.DeleteChatTracesResponse{}, s.traces.Delete(ctx, viewer, req.Msg.GetIds()))
}
