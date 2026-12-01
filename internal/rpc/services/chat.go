package services

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/nickheyer/nebu/internal/auth"
	"github.com/nickheyer/nebu/internal/chats"
	"github.com/nickheyer/nebu/internal/db"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

var _ nebuv1connect.ChatServiceHandler = (*ChatService)(nil)

// Serves each account's saved conversations
type ChatService struct {
	chats  *chats.Manager
	guard  *auth.Guard
	videos Videos
}

// What holds finished videos, the gateway: a video's bytes as the caller the headers name may read them
type Videos interface {
	VideoContent(ctx context.Context, header http.Header, id string) ([]byte, error)
}

func NewChatService(m *chats.Manager, guard *auth.Guard, videos Videos) *ChatService {
	return &ChatService{chats: m, guard: guard, videos: videos}
}

// The store behind the request's credential
func (s *ChatService) owner(h http.Header) db.ChatOwner {
	id, _ := s.guard.Identify(h)
	return chats.OwnerOf(id)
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
	return reply(&v1.DeleteConversationResponse{}, s.chats.Delete(ctx, s.owner(req.Header()), req.Msg.GetId()))
}

func (s *ChatService) DeleteTurn(ctx context.Context, req *connect.Request[v1.DeleteTurnRequest]) (*connect.Response[v1.DeleteTurnResponse], error) {
	c, err := s.chats.DeleteTurn(ctx, s.owner(req.Header()), req.Msg.GetId(), req.Msg.GetTurnId())
	return reply(&v1.DeleteTurnResponse{Conversation: c}, err)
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
